package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"charm-wallet-tui/rpc"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
)

// Activity statuses.
const (
	ActivityPending   = "pending"
	ActivityConfirmed = "confirmed"
	ActivityFailed    = "failed"
)

// Activity is one transaction submitted through the app.
type Activity struct {
	ID        int64
	TxHash    common.Hash
	Network   rpc.Network // Endpoint is only stored for fork/dev rows
	Wallet    common.Address
	Dapp      string
	Action    string
	ETHDelta  *big.Int // nil when unknown
	Tokens    []rpc.TokenDelta
	Status    string
	Block     uint64
	BlockHash string
	CreatedAt time.Time
}

// eventTables are the tables whose rows carry an endpoint tag when they came
// from a fork/dev block (see v4Migration).
var eventTables = []string{"indexed_events", "v4_pools", "v4_swaps", "v4_modify_liquidity", "v4_donates", "v4_transfers"}

// v4Migration adds the activity table and tags event rows with the fork/dev
// endpoint they came from (” = public chain). Rows saved before this
// migration keep ”. A signed tx can be valid on both mainnet and its fork, so
// activity is unique per chain and endpoint, not per hash.
const v4Migration = `
CREATE TABLE activity (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	tx_hash    TEXT    NOT NULL,
	network    TEXT    NOT NULL,
	chain_id   INTEGER NOT NULL,
	endpoint   TEXT    NOT NULL DEFAULT '',
	fork_block INTEGER NOT NULL DEFAULT 0,
	wallet     TEXT    NOT NULL,
	dapp       TEXT    NOT NULL,
	action     TEXT    NOT NULL,
	eth_delta  TEXT,
	tokens     TEXT    NOT NULL DEFAULT '[]',
	status     TEXT    NOT NULL CHECK (status IN ('pending','confirmed','failed')),
	block      INTEGER NOT NULL DEFAULT 0,
	block_hash TEXT    NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	CHECK ((network IN ('fork','dev')) = (endpoint != '')),
	UNIQUE (tx_hash, chain_id, endpoint)
);
CREATE INDEX idx_activity_wallet ON activity(wallet, created_at);
`

func migrateToV4(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var ver int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		return err
	}
	if ver >= 4 {
		return nil
	}
	if _, err := tx.Exec(v4Migration); err != nil {
		return err
	}
	for _, t := range eventTables {
		if _, err := tx.Exec(`ALTER TABLE ` + t + ` ADD COLUMN endpoint TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE INDEX idx_` + t + `_endpoint ON ` + t + `(endpoint) WHERE endpoint != ''`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("PRAGMA user_version = 4"); err != nil {
		return err
	}
	return tx.Commit()
}

// SavePendingActivity records a just-broadcast transaction. Broadcasting the
// same tx again (e.g. after its fork restarted) resets the existing row.
func (s *Store) SavePendingActivity(a Activity) error {
	kind, endpoint, forkBlock := a.Network.Kind, "", uint64(0)
	if kind == rpc.NetworkUndetected {
		kind = rpc.NetworkUnknown
	}
	if a.Network.Ephemeral() {
		endpoint, forkBlock = a.Network.Endpoint, a.Network.ForkBlock
	}
	_, err := s.db.Exec(`
		INSERT INTO activity (tx_hash, network, chain_id, endpoint, fork_block, wallet, dapp, action, status, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(tx_hash, chain_id, endpoint) DO UPDATE SET
			network = excluded.network, fork_block = excluded.fork_block, created_at = excluded.created_at,
			status = excluded.status, block = 0, block_hash = '', eth_delta = NULL, tokens = '[]'`,
		a.TxHash.Hex(), string(kind), a.Network.ChainID, endpoint, forkBlock,
		a.Wallet.Hex(), a.Dapp, a.Action, ActivityPending, a.CreatedAt.Unix())
	return err
}

const activityColumns = `id, tx_hash, network, chain_id, endpoint, fork_block, wallet, dapp, action,
	eth_delta, tokens, status, block, block_hash, created_at`

func (s *Store) queryActivity(where string, args ...any) ([]Activity, error) {
	rows, err := s.db.Query(`SELECT `+activityColumns+` FROM activity `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Activity
	for rows.Next() {
		var (
			a                          Activity
			hash, kind, wallet, tokens string
			eth                        sql.NullString
			created                    int64
		)
		if err := rows.Scan(&a.ID, &hash, &kind, &a.Network.ChainID, &a.Network.Endpoint, &a.Network.ForkBlock, &wallet,
			&a.Dapp, &a.Action, &eth, &tokens, &a.Status, &a.Block, &a.BlockHash, &created); err != nil {
			return nil, err
		}
		a.TxHash, a.Wallet = common.HexToHash(hash), common.HexToAddress(wallet)
		a.Network.Kind, a.CreatedAt = rpc.NetworkKind(kind), time.Unix(created, 0)
		if eth.Valid {
			a.ETHDelta, _ = new(big.Int).SetString(eth.String, 10)
		}
		if err := json.Unmarshal([]byte(tokens), &a.Tokens); err != nil {
			return nil, fmt.Errorf("activity %d tokens: %w", a.ID, err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListActivity returns the newest activity first, for one wallet or, with
// wallet nil, for all of them.
func (s *Store) ListActivity(wallet *common.Address, limit int) ([]Activity, error) {
	if wallet != nil {
		return s.queryActivity(`WHERE wallet = ? ORDER BY created_at DESC, id DESC LIMIT ?`, wallet.Hex(), limit)
	}
	return s.queryActivity(`ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
}

// ReconcileResult counts what ReconcileActivity changed.
type ReconcileResult struct {
	Settled       int // pending rows now confirmed or failed
	Outdated      int // fork/dev activity rows deleted
	OutdatedEvent int // fork/dev pool-event and transfer rows deleted
}

// ReconcileActivity compares saved rows with the connected node. Pending rows
// it has mined are settled. Fork/dev rows saved from this same endpoint are
// deleted when the node answers that their transaction is gone or sits in a
// different block, which is what a restarted fork looks like. Any other error
// proves nothing, so it stops and keeps the rows.
func (s *Store) ReconcileActivity(ctx context.Context, client *rpc.Client) (ReconcileResult, error) {
	var res ReconcileResult
	net := client.Network

	rows, err := s.queryActivity(`WHERE endpoint = ? AND endpoint != ''`, net.Endpoint)
	if err != nil {
		return res, err
	}
	if !net.Ephemeral() && net.ChainID != 0 {
		pending, err := s.queryActivity(`WHERE endpoint = '' AND chain_id = ? AND status = ?`, net.ChainID, ActivityPending)
		if err != nil {
			return res, err
		}
		rows = append(rows, pending...)
	}
	for _, a := range rows {
		receipt, err := client.TransactionReceipt(ctx, a.TxHash)
		gone := errors.Is(err, ethereum.NotFound)
		if err != nil && !gone {
			return res, fmt.Errorf("check tx %s: %w", a.TxHash.Hex(), err)
		}
		if gone && a.Status == ActivityPending {
			if _, _, err := client.TransactionByHash(ctx, a.TxHash); err == nil {
				continue // still in the mempool
			} else if !errors.Is(err, ethereum.NotFound) {
				return res, fmt.Errorf("check tx %s: %w", a.TxHash.Hex(), err)
			}
		}
		switch {
		case gone || (a.Status != ActivityPending && receipt.BlockHash.Hex() != a.BlockHash):
			n, err := s.deleteOutdatedActivity(a)
			if err != nil {
				return res, err
			}
			res.Outdated += n
		case a.Status == ActivityPending:
			if err := s.settle(a, rpc.GetTxEffects(ctx, client, a.Wallet, receipt)); err != nil {
				return res, err
			}
			res.Settled++
		}
	}

	res.OutdatedEvent, err = s.deleteOutdatedEvents(ctx, client)
	return res, err
}

func (s *Store) settle(a Activity, fx rpc.TxEffects) error {
	status := ActivityFailed
	if fx.Success {
		status = ActivityConfirmed
	}
	var eth any
	if fx.ETHDelta != nil {
		eth = fx.ETHDelta.String()
	}
	tokens := fx.Tokens
	if tokens == nil {
		tokens = []rpc.TokenDelta{}
	}
	js, err := json.Marshal(tokens)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE activity SET status = ?, block = ?, block_hash = ?, eth_delta = ?, tokens = ? WHERE id = ?`,
		status, fx.Block, fx.BlockHash.Hex(), eth, string(js), a.ID)
	return err
}

// deleteOutdatedActivity deletes a fork/dev row. The WHERE clause, not the
// caller, guarantees that public-chain rows survive, and that a row
// re-broadcast since it was read does too.
func (s *Store) deleteOutdatedActivity(a Activity) (int, error) {
	r, err := s.db.Exec(`DELETE FROM activity
		WHERE id = ? AND network IN ('fork','dev') AND endpoint != ''
		  AND status = ? AND block_hash = ? AND created_at = ?`,
		a.ID, a.Status, a.BlockHash, a.CreatedAt.Unix())
	if err != nil {
		return 0, err
	}
	n, err := r.RowsAffected()
	return int(n), err
}

// deleteOutdatedEvents applies the same rule to the tagged event rows.
func (s *Store) deleteOutdatedEvents(ctx context.Context, client *rpc.Client) (int, error) {
	type txAt struct {
		hash  string
		block uint64
	}
	endpoint, total := client.Network.Endpoint, 0
	if endpoint == "" {
		return 0, nil
	}
	seen := map[txAt]bool{}
	for _, t := range eventTables {
		rows, err := s.db.Query(`SELECT DISTINCT tx_hash, block FROM `+t+` WHERE endpoint = ? AND endpoint != ''`, endpoint)
		if err != nil {
			return total, err
		}
		for rows.Next() {
			var x txAt
			if err := rows.Scan(&x.hash, &x.block); err != nil {
				rows.Close()
				return total, err
			}
			seen[x] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
	}
	for x := range seen {
		receipt, err := client.TransactionReceipt(ctx, common.HexToHash(x.hash))
		if err != nil && !errors.Is(err, ethereum.NotFound) {
			return total, fmt.Errorf("check tx %s: %w", x.hash, err)
		}
		if err == nil && receipt.BlockNumber.Uint64() == x.block {
			continue
		}
		for _, t := range eventTables {
			r, err := s.db.Exec(`DELETE FROM `+t+` WHERE endpoint = ? AND endpoint != '' AND tx_hash = ? AND block = ?`, endpoint, x.hash, x.block)
			if err != nil {
				return total, err
			}
			n, _ := r.RowsAffected()
			total += int(n)
		}
	}
	return total, nil
}

// insertEvent stores an event row tagged with endpoint. A row left by a
// different fork/dev node gives way first; otherwise it would block, and so
// hide, the same pool or tx on this chain.
func (s *Store) insertEvent(table, keyWhere string, keyArgs []any, endpoint, insert string, args ...any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM `+table+` WHERE `+keyWhere+` AND endpoint != '' AND endpoint != ?`,
		append(append([]any{}, keyArgs...), endpoint)...); err != nil {
		return err
	}
	if _, err := tx.Exec(insert, append(args, endpoint)...); err != nil {
		return err
	}
	return tx.Commit()
}
