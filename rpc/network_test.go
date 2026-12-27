package rpc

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
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

func TestDetectNetwork(t *testing.T) {
	const noMethod = `"error":{"code":-32601,"message":"method not found"}`
	tests := []struct {
		name    string
		chainID int64
		replies map[string]string // method → "result"/"error" member; missing = HTTP 500
		want    Network
	}{
		{"mainnet node", 1, map[string]string{"web3_clientVersion": `"result":"reth/v1.10.2"`}, Network{Kind: NetworkMainnet}},
		{"version not served", 1, map[string]string{"web3_clientVersion": noMethod}, Network{Kind: NetworkMainnet}},
		{"no answer", 1, nil, Network{Kind: NetworkUndetected}},
		{"sepolia", 11155111, map[string]string{"web3_clientVersion": `"result":"Geth/v1"`}, Network{Kind: NetworkTestnet}},
		{"other chain", 8453, map[string]string{"web3_clientVersion": `"result":"Geth/v1"`}, Network{Kind: NetworkUnknown}},
		{"geth dev", 1337, map[string]string{"web3_clientVersion": `"result":"Geth/v1"`}, Network{Kind: NetworkDev}},
		{"anvil fork", 1, map[string]string{"web3_clientVersion": `"result":"anvil/v1.3.0"`, "anvil_nodeInfo": `"result":{"forkConfig":{"forkBlockNumber":100}}`}, Network{Kind: NetworkFork, ForkBlock: 100}},
		{"anvil dev", 1, map[string]string{"web3_clientVersion": `"result":"anvil/v1.3.0"`, "anvil_nodeInfo": `"result":{"forkConfig":{"forkBlockNumber":null}}`}, Network{Kind: NetworkDev}},
		{"anvil info fails", 1, map[string]string{"web3_clientVersion": `"result":"anvil/v1.3.0"`}, Network{Kind: NetworkUndetected}},
		{"hardhat fork", 31337, map[string]string{"web3_clientVersion": `"result":"HardhatNetwork/2.22"`, "hardhat_metadata": `"result":{"forkedNetwork":{"forkBlockNumber":7}}`}, Network{Kind: NetworkFork, ForkBlock: 7}},
		{"hardhat dev", 31337, map[string]string{"web3_clientVersion": `"result":"HardhatNetwork/2.22"`, "hardhat_metadata": `"result":{}`}, Network{Kind: NetworkDev}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				reply, ok := tt.replies[req.Method]
				if !ok {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, req.ID, reply)
			}))
			defer srv.Close()
			c, err := ethclient.Dial(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			tt.want.ChainID, tt.want.Endpoint = uint64(tt.chainID), EndpointID(srv.URL)
			if got := DetectNetwork(context.Background(), c, big.NewInt(tt.chainID), srv.URL); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestEndpointID(t *testing.T) {
	if a, b := EndpointID("http://127.0.0.1:8546/"), EndpointID("ws://localhost:8546"); a != "localhost:8546" || a != b {
		t.Errorf("local endpoints: %q %q", a, b)
	}
	a, b := EndpointID("https://x.io/v3/SECRETKEY"), EndpointID("https://x.io/v3/OTHER")
	if a == b || strings.Contains(a, "SECRETKEY") || !strings.HasPrefix(a, "x.io#") {
		t.Errorf("hosted endpoints: %q %q", a, b)
	}
}

func TestLocalEndpoint(t *testing.T) {
	fork := Network{Kind: NetworkFork, Endpoint: "e", ForkBlock: 100}
	if fork.LocalEndpoint(100) != "" || fork.LocalEndpoint(101) != "e" {
		t.Error("only blocks after the fork point are local")
	}
	if (Network{Kind: NetworkDev, Endpoint: "e"}).LocalEndpoint(0) != "e" || (Network{Kind: NetworkMainnet, Endpoint: "e"}).LocalEndpoint(5) != "" {
		t.Error("dev blocks are always local, mainnet blocks never")
	}
}

func TestTransferDeltas(t *testing.T) {
	me, other := common.Address{1}, common.Address{2}
	a, b := common.Address{0xa}, common.Address{0xb}
	h := func(x common.Address) common.Hash { return common.BytesToHash(x.Bytes()) }
	tr := func(tok, from, to common.Address, n int64) *types.Log {
		return &types.Log{Address: tok, Topics: []common.Hash{erc20TransferTopic, h(from), h(to)}, Data: common.BigToHash(big.NewInt(n)).Bytes()}
	}
	nft := tr(b, other, me, 1)
	nft.Topics, nft.Data = append(nft.Topics, common.Hash{9}), nil
	order, d := transferDeltas([]*types.Log{tr(a, me, other, 10), tr(a, other, me, 3), tr(b, other, other, 5), tr(b, me, me, 4), nft, nil}, me)
	if len(order) != 2 || d[a].Int64() != -7 || d[b].Sign() != 0 {
		t.Errorf("order=%v deltas=%v", order, d)
	}
}
