package rpc

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

var erc20TransferTopic = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))

// TokenDelta is one token's net change for a wallet, in base units.
// Decimals is -1 when the token's metadata couldn't be read.
type TokenDelta struct {
	Address  string `json:"address"`
	Symbol   string `json:"symbol"`
	Decimals int    `json:"decimals"`
	Delta    string `json:"delta"`
}

// TxEffects is what a mined transaction did to its sender's balances.
type TxEffects struct {
	Success   bool
	Block     uint64
	BlockHash common.Hash
	ETHDelta  *big.Int // excluding gas; nil when it can't be determined
	Tokens    []TokenDelta
}

// GetTxEffects derives wallet's balance changes from a receipt.
func GetTxEffects(ctx context.Context, client *Client, wallet common.Address, receipt *types.Receipt) TxEffects {
	fx := TxEffects{
		Success:   receipt.Status == types.ReceiptStatusSuccessful,
		Block:     receipt.BlockNumber.Uint64(),
		BlockHash: receipt.BlockHash,
	}
	if !fx.Success {
		fx.ETHDelta = new(big.Int)
		return fx
	}
	fx.ETHDelta, _ = ethDelta(ctx, client, wallet, receipt)

	order, deltas := transferDeltas(receipt.Logs, wallet)
	for _, tok := range order {
		if deltas[tok].Sign() == 0 {
			continue
		}
		d := TokenDelta{Address: tok.Hex(), Decimals: -1, Delta: deltas[tok].String()}
		if symbol, _, decimals, _, err := FetchERC20Metadata(ctx, client.Client, tok); err == nil {
			d.Symbol, d.Decimals = symbol, int(decimals)
		}
		fx.Tokens = append(fx.Tokens, d)
	}
	return fx
}

// transferDeltas nets the ERC-20 Transfer logs touching wallet, per token in
// first-seen order. ERC-721 transfers index the token ID (4 topics) and are skipped.
func transferDeltas(logs []*types.Log, wallet common.Address) ([]common.Address, map[common.Address]*big.Int) {
	var order []common.Address
	deltas := map[common.Address]*big.Int{}
	for _, l := range logs {
		if l == nil || len(l.Topics) != 3 || l.Topics[0] != erc20TransferTopic || len(l.Data) != 32 {
			continue
		}
		from, to := common.BytesToAddress(l.Topics[1].Bytes()), common.BytesToAddress(l.Topics[2].Bytes())
		if from != wallet && to != wallet {
			continue
		}
		if deltas[l.Address] == nil {
			deltas[l.Address] = new(big.Int)
			order = append(order, l.Address)
		}
		amt := new(big.Int).SetBytes(l.Data)
		if to == wallet {
			deltas[l.Address].Add(deltas[l.Address], amt)
		}
		if from == wallet {
			deltas[l.Address].Sub(deltas[l.Address], amt)
		}
	}
	return order, deltas
}

// ethDelta compares wallet's balance across the tx's block and adds the gas
// back. Native ETH moved by contracts leaves no log, so this is the only
// general source. It is only attributable to this tx when the wallet sent
// nothing else in the block.
func ethDelta(ctx context.Context, client *Client, wallet common.Address, receipt *types.Receipt) (*big.Int, error) {
	at := receipt.BlockNumber
	prev := new(big.Int).Sub(at, big.NewInt(1))
	nonceBefore, err := client.NonceAt(ctx, wallet, prev)
	if err != nil {
		return nil, err
	}
	nonceAfter, err := client.NonceAt(ctx, wallet, at)
	if err != nil {
		return nil, err
	}
	if nonceAfter != nonceBefore+1 || receipt.EffectiveGasPrice == nil {
		return nil, fmt.Errorf("balance change not attributable to one tx")
	}
	before, err := client.BalanceAt(ctx, wallet, prev)
	if err != nil {
		return nil, err
	}
	after, err := client.BalanceAt(ctx, wallet, at)
	if err != nil {
		return nil, err
	}
	gas := new(big.Int).Mul(receipt.EffectiveGasPrice, new(big.Int).SetUint64(receipt.GasUsed))
	return after.Sub(after, before).Add(after, gas), nil
}
