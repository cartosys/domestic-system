package helpers

import (
	"math/big"
	"testing"

	"charm-wallet-tui/rpc"

	"github.com/ethereum/go-ethereum/common"
)

func TestClassifyTx(t *testing.T) {
	one := big.NewInt(1)
	addrs := UniswapAddressesForChain(one)
	any := common.Address{0x99}
	pack := func(name string, args ...interface{}) []byte {
		t.Helper()
		b, err := v4PosMgrABI.Pack(name, args...)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	modify := func(actions ...byte) []byte {
		u, err := unlockArgs.Pack(actions, [][]byte{})
		if err != nil {
			t.Fatal(err)
		}
		return pack("modifyLiquidities", u, one)
	}
	create := pack("initializePool", V4PoolKey{Currency1: any, Fee: 500, TickSpacing: 10}.abiTuple(), one)
	addr := func(sel []byte, a common.Address) []byte {
		return append(append([]byte{}, sel...), append(common.LeftPadBytes(a.Bytes(), 32), make([]byte, 32)...)...)
	}
	terra := common.HexToAddress(TerraContractAddress)

	tests := []struct {
		name         string
		to           *common.Address
		data         []byte
		dapp, action string
	}{
		{"deploy", nil, []byte{1, 2, 3, 4}, "Other", "Deploy contract"},
		{"send", &any, nil, "Wallet", "Send ETH"},
		{"short data", &any, []byte{1}, "Other", "Contract call"},
		{"v2", &addrs.Router, []byte{1, 2, 3, 4}, "Uniswap V2", "Swap"},
		{"v3", &addrs.SwapRouterV3, []byte{1, 2, 3, 4}, "Uniswap V3", "Swap"},
		{"v4", &addrs.UniversalRouter, []byte{1, 2, 3, 4}, "Uniswap V4", "Swap"},
		{"mint", &addrs.V4PositionManager, modify(v4ActionMintPosition, v4ActionSettlePair), "Uniswap V4", "Add liquidity"},
		{"burn", &addrs.V4PositionManager, modify(v4ActionBurnPosition, v4ActionTakePair), "Uniswap V4", "Remove liquidity"},
		{"permit then mint", &addrs.V4PositionManager, pack("multicall", [][]byte{{9, 9, 9, 9}, modify(v4ActionMintPosition)}), "Uniswap V4", "Add liquidity"},
		{"create and mint", &addrs.V4PositionManager, pack("multicall", [][]byte{create, modify(v4ActionMintPosition)}), "Uniswap V4", "Create pool + add"},
		{"create", &addrs.V4PositionManager, create, "Uniswap V4", "Create pool"},
		{"garbage to posm", &addrs.V4PositionManager, append(pack("multicall", [][]byte{})[:4], 0xff), "Uniswap V4", "Position call"},
		{"deposit", &any, BuildPoolPartyDepositETHCalldata(any, one), "Pool Party", "Deposit"},
		{"withdraw", &any, BuildPoolPartyRedeemETHCalldata(one, any, one), "Pool Party", "Withdraw"},
		{"terra", &terra, TerraClaimSelector, "Terra Nullius", "Claim"},
		{"approve permit2", &any, addr(activityApproveSelector, rpc.Permit2Address), "Uniswap", "Approve"},
		{"approve other", &any, addr(activityApproveSelector, any), "Wallet", "Approve"},
		{"token send", &any, addr(activityTransferSelector, any), "Wallet", "Send token"},
		{"unknown", &any, []byte{1, 2, 3, 4}, "Other", "Contract call"},
	}
	for _, tt := range tests {
		if d, a := ClassifyTx(one, tt.to, tt.data); d != tt.dapp || a != tt.action {
			t.Errorf("%s: got %q/%q, want %q/%q", tt.name, d, a, tt.dapp, tt.action)
		}
	}
}
