package helpers

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
)

type ppFakeToken struct {
	name  string
	asset common.Address
}

// ppFakeNode is a minimal JSON-RPC node. tokens have code; mints are the
// addresses that emitted a seed mint, oldest first.
type ppFakeNode struct {
	version string
	fork    uint64
	latest  uint64
	tokens  map[common.Address]ppFakeToken
	mints   []common.Address
	calls   map[string]int
	from    string
}

func (n *ppFakeNode) dial(t *testing.T) *ethclient.Client {
	t.Helper()
	n.calls = map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		n.calls[req.Method]++
		var result any
		switch req.Method {
		case "web3_clientVersion":
			result = n.version
		case "anvil_nodeInfo":
			result = map[string]any{"forkConfig": map[string]any{"forkBlockNumber": n.fork}}
		case "eth_blockNumber":
			result = hexutil.Uint64(n.latest)
		case "eth_getBalance":
			result = "0x7"
		case "eth_getCode":
			var a common.Address
			_ = json.Unmarshal(req.Params[0], &a)
			result = "0x"
			if _, ok := n.tokens[a]; ok {
				result = "0x60"
			}
		case "eth_getLogs":
			var q struct {
				FromBlock string `json:"fromBlock"`
			}
			_ = json.Unmarshal(req.Params[0], &q)
			n.from = q.FromBlock
			logs := []map[string]any{}
			for i, a := range n.mints {
				logs = append(logs, map[string]any{
					"address": a, "data": "0x", "topics": []common.Hash{poolPartyTransferTopic, {}, common.BytesToHash(poolPartySeedReceiver.Bytes())},
					"blockNumber": hexutil.Uint64(n.fork + 1 + uint64(i)), "transactionHash": common.Hash{1}, "transactionIndex": "0x0",
					"blockHash": common.Hash{2}, "logIndex": "0x0", "removed": false,
				})
			}
			result = logs
		case "eth_call":
			var c struct {
				To    common.Address `json:"to"`
				Input hexutil.Bytes  `json:"input"`
			}
			_ = json.Unmarshal(req.Params[0], &c)
			tok := n.tokens[c.To]
			switch string(c.Input[:4]) {
			case string(poolPartyNameSelector):
				out := append(ppWord(big.NewInt(32)), ppWord(big.NewInt(int64(len(tok.name))))...)
				result = hexutil.Bytes(append(out, common.RightPadBytes([]byte(tok.name), 32)...))
			case string(poolPartyAssetSelector):
				result = hexutil.Bytes(common.LeftPadBytes(tok.asset.Bytes(), 32))
			default:
				result = hexutil.Bytes(ppWord(big.NewInt(5)))
			}
		default:
			t.Errorf("unexpected method %s", req.Method)
		}
		b, _ := json.Marshal(result)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, b)
	}))
	t.Cleanup(srv.Close)
	c, err := ethclient.DialContext(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestLoadPoolPartyStateVaultResolution(t *testing.T) {
	def := common.HexToAddress(PoolPartyAddress)
	a, b, c := common.Address{0xa}, common.Address{0xb}, common.Address{0xc}
	vault := ppFakeToken{"Pool Party", WETHAddress}

	tests := []struct {
		name     string
		version  string
		latest   uint64
		tokens   map[common.Address]ppFakeToken
		mints    []common.Address
		session  common.Address
		want     common.Address
		searched bool
	}{
		{"default address present", "anvil/v1.3.0", 105, map[common.Address]ppFakeToken{def: vault, a: vault}, []common.Address{a}, common.Address{}, def, false},
		{"newest vault found", "anvil/v1.3.0", 105, map[common.Address]ppFakeToken{a: vault, b: vault}, []common.Address{a, b}, common.Address{}, b, true},
		{"other tokens skipped", "anvil/v1.3.0", 105, map[common.Address]ppFakeToken{a: vault, b: {"Pool Party", c}, c: {"Pool Farty", WETHAddress}}, []common.Address{a, b, c}, common.Address{}, a, true},
		{"session vault kept after redeploy", "anvil/v1.3.0", 105, map[common.Address]ppFakeToken{a: vault, b: vault}, []common.Address{a, b}, a, a, false},
		{"session vault wiped by restart", "anvil/v1.3.0", 105, map[common.Address]ppFakeToken{b: vault}, []common.Address{b}, a, b, true},
		{"nothing deployed", "anvil/v1.3.0", 105, nil, nil, common.Address{}, common.Address{}, true},
		{"no local blocks", "anvil/v1.3.0", 100, nil, nil, common.Address{}, common.Address{}, false},
		{"public node never searched", "reth/v1.10.2", 105, map[common.Address]ppFakeToken{a: vault}, []common.Address{a}, a, common.Address{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := &ppFakeNode{version: tt.version, fork: 100, latest: tt.latest, tokens: tt.tokens, mints: tt.mints}
			st, err := LoadPoolPartyState(n.dial(t), common.Address{1}, tt.session)
			if err != nil {
				t.Fatal(err)
			}
			if st.Vault != tt.want || st.Deployed != (tt.want != common.Address{}) {
				t.Errorf("vault = %s deployed = %v, want %s", st.Vault, st.Deployed, tt.want)
			}
			if st.LocalFork != strings.HasPrefix(tt.version, "anvil") {
				t.Errorf("LocalFork = %v for %s", st.LocalFork, tt.version)
			}
			if got := n.calls["eth_getLogs"] > 0; got != tt.searched {
				t.Errorf("searched = %v, want %v", got, tt.searched)
			}
			if tt.searched && n.from != "0x65" {
				t.Errorf("search started at %s, want the block after the fork (0x65)", n.from)
			}
		})
	}
}
