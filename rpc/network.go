package rpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"net/url"
	"strings"

	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// NetworkKind says how long data read from a node can be trusted: fork and dev
// chains vanish when their process stops, the others don't.
type NetworkKind string

const (
	NetworkUndetected NetworkKind = "" // detection failed; could be anything
	NetworkMainnet    NetworkKind = "mainnet"
	NetworkTestnet    NetworkKind = "testnet"
	NetworkFork       NetworkKind = "fork"
	NetworkDev        NetworkKind = "dev"
	NetworkUnknown    NetworkKind = "unknown" // a chain ID we have no label for
)

// Network identifies the chain behind an RPC endpoint. A mainnet fork reports
// chain ID 1 too, so ChainID alone can't tell the two apart.
type Network struct {
	Kind      NetworkKind
	ChainID   uint64
	Endpoint  string // see EndpointID
	ForkBlock uint64 // last block shared with the upstream chain (forks only)
}

// Ephemeral reports whether the chain disappears when its node stops.
func (n Network) Ephemeral() bool { return n.Kind == NetworkFork || n.Kind == NetworkDev }

// LocalEndpoint returns the endpoint to tag data from block with, or "" when
// the block belongs to a public chain (including a fork's inherited history).
func (n Network) LocalEndpoint(block uint64) string {
	if n.Ephemeral() && (n.Kind == NetworkDev || block > n.ForkBlock) {
		return n.Endpoint
	}
	return ""
}

// EndpointID names an RPC endpoint without exposing credentials: host and port
// only, plus a short hash when a path or query tells endpoints on one host apart.
func EndpointID(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		sum := sha256.Sum256([]byte(rawURL))
		return "endpoint#" + hex.EncodeToString(sum[:4])
	}
	host := strings.ToLower(u.Host)
	if h := u.Hostname(); h == "127.0.0.1" || h == "::1" {
		host = "localhost"
		if p := u.Port(); p != "" {
			host += ":" + p
		}
	}
	if rest := strings.TrimSuffix(u.EscapedPath(), "/") + "?" + u.RawQuery; rest != "?" {
		sum := sha256.Sum256([]byte(rest))
		host += "#" + hex.EncodeToString(sum[:4])
	}
	return host
}

// DetectNetwork classifies the connected node by what it reports about itself,
// never by its URL: a localhost node may well be a real mainnet node. A hosted
// fork that hides its client name is indistinguishable from the real chain.
func DetectNetwork(ctx context.Context, client *ethclient.Client, chainID *big.Int, rawURL string) Network {
	n := Network{Endpoint: EndpointID(rawURL)}
	if chainID == nil {
		return n
	}
	n.ChainID = chainID.Uint64()

	var version string
	if err := client.Client().CallContext(ctx, &version, "web3_clientVersion"); err != nil {
		// A JSON-RPC error means the node answered but doesn't serve the
		// method, as some hosted providers do. Anything else is no answer.
		var rpcErr gethrpc.Error
		if !errors.As(err, &rpcErr) {
			return n
		}
	}
	version = strings.ToLower(version)

	switch {
	case strings.HasPrefix(version, "anvil"):
		var info struct {
			ForkConfig struct {
				ForkBlockNumber *uint64 `json:"forkBlockNumber"`
			} `json:"forkConfig"`
		}
		if err := client.Client().CallContext(ctx, &info, "anvil_nodeInfo"); err != nil {
			return n
		}
		n.setFork(info.ForkConfig.ForkBlockNumber)
	case strings.HasPrefix(version, "hardhat"):
		var meta struct {
			ForkedNetwork *struct {
				ForkBlockNumber *uint64 `json:"forkBlockNumber"`
			} `json:"forkedNetwork"`
		}
		if err := client.Client().CallContext(ctx, &meta, "hardhat_metadata"); err != nil {
			return n
		}
		if meta.ForkedNetwork != nil {
			n.setFork(meta.ForkedNetwork.ForkBlockNumber)
		} else {
			n.Kind = NetworkDev
		}
	case strings.HasPrefix(version, "ganache"):
		n.Kind = NetworkDev
	default:
		n.Kind = kindForChainID(n.ChainID)
	}
	return n
}

func (n *Network) setFork(block *uint64) {
	if block == nil {
		n.Kind = NetworkDev
		return
	}
	n.Kind, n.ForkBlock = NetworkFork, *block
}

func kindForChainID(id uint64) NetworkKind {
	switch id {
	case 1:
		return NetworkMainnet
	case 5, 17000, 560048, 11155111: // Goerli, Holesky, Hoodi, Sepolia
		return NetworkTestnet
	case 1337, 31337: // geth --dev, Hardhat/Foundry defaults
		return NetworkDev
	}
	return NetworkUnknown
}
