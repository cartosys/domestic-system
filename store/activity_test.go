package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"charm-wallet-tui/indexer"
	"charm-wallet-tui/rpc"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// fakeChain is a JSON-RPC node knowing only the given receipts.
type fakeChain struct {
	receipts map[common.Hash]*types.Receipt
	down     bool
}

func (f *fakeChain) client(t *testing.T, net rpc.Network) *rpc.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var result any
		switch req.Method {
		case "eth_getTransactionReceipt":
			if rc := f.receipts[common.HexToHash(req.Params[0].(string))]; rc != nil {
				result = rc
			}
		case "eth_getTransactionByHash":
		case "eth_getTransactionCount": // nonce 4 → 5 across block 101
			result = hexutil.Uint64(4)
			if req.Params[1] == "0x65" {
				result = hexutil.Uint64(5)
			}
		case "eth_getBalance": // 1000 before, 700 after, of which 100 gas
			result = "0x3e8"
			if req.Params[1] == "0x65" {
				result = "0x2bc"
			}
		default:
			t.Errorf("unexpected method %s", req.Method)
		}
		b, err := json.Marshal(result)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, b)
	}))
	t.Cleanup(srv.Close)
	c, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return &rpc.Client{Client: c, Network: net}
}

func receipt(tx common.Hash, block int64, blockHash common.Hash, status uint64) *types.Receipt {
	return &types.Receipt{TxHash: tx, BlockNumber: big.NewInt(block), BlockHash: blockHash, Status: status,
		GasUsed: 10, EffectiveGasPrice: big.NewInt(10), Logs: []*types.Log{}}
}

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var (
	forkNet = rpc.Network{Kind: rpc.NetworkFork, ChainID: 1, Endpoint: "localhost:8546", ForkBlock: 100}
	mainNet = rpc.Network{Kind: rpc.NetworkMainnet, ChainID: 1, Endpoint: "localhost:8545"}
	wallet  = common.Address{0x11}
	txA     = common.Hash{0xa}
	txB     = common.Hash{0xb}
	blk     = common.Hash{0x65}
)

func TestActivityLifecycle(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	save := func(tx common.Hash, net rpc.Network) {
		t.Helper()
		if err := s.SavePendingActivity(Activity{TxHash: tx, Network: net, Wallet: wallet, Dapp: "Pool Party", Action: "Deposit", CreatedAt: time.Unix(1000, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	list := func() []Activity {
		t.Helper()
		rows, err := s.ListActivity(nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	reconcile := func(f *fakeChain, net rpc.Network) (ReconcileResult, error) {
		t.Helper()
		return s.ReconcileActivity(ctx, f.client(t, net))
	}

	// The same signed tx is valid on mainnet and its fork: two rows.
	save(txA, forkNet)
	save(txA, mainNet)
	save(txB, rpc.Network{ChainID: 1}) // undetected network
	fork := &fakeChain{receipts: map[common.Hash]*types.Receipt{txA: receipt(txA, 101, blk, 1)}}
	if r, err := reconcile(fork, forkNet); err != nil || r != (ReconcileResult{Settled: 1}) {
		t.Fatalf("settle: %+v %v", r, err)
	}
	rows := list()
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for _, a := range rows {
		if a.Network.Kind == rpc.NetworkFork {
			if a.Status != ActivityConfirmed || a.Block != 101 || a.ETHDelta == nil || a.ETHDelta.Int64() != -200 {
				t.Errorf("fork row: %+v", a)
			}
		} else if a.Status != ActivityPending || a.Network.Endpoint != "" {
			t.Errorf("public row touched by the fork: %+v", a)
		}
	}

	// Still there (same process, or restarted with --state): kept.
	if r, err := reconcile(fork, forkNet); err != nil || r != (ReconcileResult{}) {
		t.Errorf("unchanged fork: %+v %v", r, err)
	}
	// Node offline: an error, and nothing deleted.
	if r, err := reconcile(&fakeChain{down: true}, forkNet); err == nil || r.Outdated != 0 || len(list()) != 3 {
		t.Errorf("offline: %+v %v rows=%d", r, err, len(list()))
	}
	// A different fork endpoint says nothing about this one.
	other := forkNet
	other.Endpoint = "localhost:9999"
	if r, err := reconcile(&fakeChain{}, other); err != nil || r.Outdated != 0 {
		t.Errorf("other endpoint: %+v %v", r, err)
	}
	// Restarted fresh: the fork row goes, public rows stay.
	if r, err := reconcile(&fakeChain{}, forkNet); err != nil || r != (ReconcileResult{Outdated: 1}) {
		t.Errorf("restart: %+v %v", r, err)
	}
	// Mainnet not knowing a pending tx never deletes it.
	if r, err := reconcile(&fakeChain{}, mainNet); err != nil || r.Outdated != 0 || len(list()) != 2 {
		t.Errorf("mainnet: %+v %v rows=%d", r, err, len(list()))
	}
	// Failed tx, on mainnet.
	if _, err := reconcile(&fakeChain{receipts: map[common.Hash]*types.Receipt{txA: receipt(txA, 101, blk, 0)}}, mainNet); err != nil {
		t.Fatal(err)
	}
	for _, a := range list() {
		if a.Network.Kind == rpc.NetworkMainnet && a.Status != ActivityFailed {
			t.Errorf("mainnet row = %+v, want failed", a)
		}
	}

	// Same tx mined in a different block after a restart: outdated.
	save(txA, forkNet)
	if _, err := reconcile(fork, forkNet); err != nil {
		t.Fatal(err)
	}
	moved := &fakeChain{receipts: map[common.Hash]*types.Receipt{txA: receipt(txA, 101, common.Hash{0x66}, 1)}}
	if r, err := reconcile(moved, forkNet); err != nil || r.Outdated != 1 {
		t.Errorf("different block: %+v %v", r, err)
	}
	// The delete statement itself refuses public rows.
	for _, a := range list() {
		if n, err := s.deleteOutdatedActivity(a); err != nil || n != 0 {
			t.Errorf("deleted public row %+v (%v)", a, err)
		}
	}
}

func TestForkEventsTaggedAndDeleted(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	pool := func(id byte, tx common.Hash, block uint64, net rpc.Network) {
		t.Helper()
		for _, kind := range []indexer.V4EventKind{indexer.V4KindInitialize, indexer.V4KindSwap, indexer.V4KindModifyLiquidity, indexer.V4KindDonate, indexer.V4KindTransfer} {
			ev := indexer.V4PoolEvent{Kind: kind, PoolID: common.Hash{id}, Block: block, TxHash: tx, LogIndex: uint(kind)}
			if err := s.SaveV4PoolEvent(ev, net.LocalEndpoint(block)); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.SaveEvent(indexer.IndexedEvent{Block: block, TxHash: tx, LogIndex: 9}, net.LocalEndpoint(block)); err != nil {
			t.Fatal(err)
		}
	}
	count := func(endpoint string) int {
		t.Helper()
		_, n, err := s.V4PoolStatsPage("", endpoint, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := s.RecentEvents(10, endpoint)
		if err != nil || len(ev) != n {
			t.Fatalf("events = %d, pools = %d, err %v", len(ev), n, err)
		}
		return n
	}
	pool(1, txA, 99, forkNet)  // inherited mainnet history
	pool(2, txB, 101, forkNet) // made on the fork
	if on, off := count(forkNet.Endpoint), count(""); on != 2 || off != 1 {
		t.Fatalf("visible pools: on fork %d, elsewhere %d; want 2 and 1", on, off)
	}
	if r, err := s.ReconcileActivity(ctx, (&fakeChain{down: true}).client(t, forkNet)); err == nil || r.OutdatedEvent != 0 {
		t.Errorf("offline: %+v %v", r, err)
	}
	if r, err := s.ReconcileActivity(ctx, (&fakeChain{}).client(t, forkNet)); err != nil || r.OutdatedEvent != 6 {
		t.Errorf("restart: %+v %v, want 6 event rows deleted", r, err)
	}
	if n := count(forkNet.Endpoint); n != 1 {
		t.Errorf("pools after cleanup = %d, want the inherited one", n)
	}

	// A fork's row must not hide the same pool once it exists on mainnet,
	// nor may the fork's copy replace the mainnet one.
	pool(3, common.Hash{0xc}, 101, forkNet)
	pool(3, common.Hash{0xd}, 200, mainNet)
	pool(3, common.Hash{0xc}, 101, forkNet)
	rows, _, err := s.V4PoolStatsPage("", "", 10, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	for _, r := range rows {
		if r.PoolID == (common.Hash{3}).Hex() && (r.Block != 200 || r.Swaps != 1) {
			t.Errorf("mainnet pool 3: block %d swaps %d", r.Block, r.Swaps)
		}
	}
}

func TestMigrateV3ToV4KeepsRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v3.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(baseSchema); err != nil {
		t.Fatal(err)
	}
	for _, m := range []func(*sql.DB) error{migrateToV1, migrateToV2, migrateToV3} {
		if err := m(db); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO v4_pools(pool_id, block, tx_hash, log_index, currency0, currency1, fee, tick_spacing, hooks, sqrt_price, init_tick)
		VALUES ('p', 1, 't', 0, 'a', 'b', 1, 1, 'h', '0', 0)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for i := 0; i < 2; i++ { // reopening must not migrate twice
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, n, err := s.V4PoolStatsPage("", "", 10, 0); err != nil || n != 1 {
			t.Errorf("open %d: pools = %d, err %v", i, n, err)
		}
		s.Close()
	}
}
