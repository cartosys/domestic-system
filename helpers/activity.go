package helpers

import (
	"bytes"
	"math/big"

	"charm-wallet-tui/rpc"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	activityApproveSelector  = crypto.Keccak256([]byte("approve(address,uint256)"))[:4]
	activityTransferSelector = crypto.Keccak256([]byte("transfer(address,uint256)"))[:4]
)

// ClassifyTx names the dApp and action of a transaction from its recipient
// and calldata alone, so it also works for transactions packaged elsewhere.
// to is nil for a contract creation.
func ClassifyTx(chainID *big.Int, to *common.Address, data []byte) (dapp, action string) {
	if to == nil {
		return "Other", "Deploy contract"
	}
	if len(data) == 0 {
		return "Wallet", "Send ETH"
	}
	if len(data) < 4 {
		return "Other", "Contract call"
	}
	sel, addrs := data[:4], UniswapAddressesForChain(chainID)
	is := func(a common.Address) bool { return a != (common.Address{}) && *to == a }

	switch {
	case is(addrs.Router):
		return "Uniswap V2", "Swap"
	case is(addrs.SwapRouterV3):
		return "Uniswap V3", "Swap"
	case is(addrs.UniversalRouter):
		return "Uniswap V4", "Swap"
	case is(addrs.V4PositionManager):
		return "Uniswap V4", positionManagerAction(data)
	case *to == common.HexToAddress(TerraContractAddress) && bytes.Equal(sel, TerraClaimSelector):
		return "Terra Nullius", "Claim"
	// The vault's address changes with each deploy, so match its functions.
	case bytes.Equal(sel, poolPartyDepositETHSelector):
		return "Pool Party", "Deposit"
	case bytes.Equal(sel, poolPartyRedeemETHSelector):
		return "Pool Party", "Withdraw"
	case bytes.Equal(sel, activityTransferSelector):
		return "Wallet", "Send token"
	case bytes.Equal(sel, activityApproveSelector):
		if len(data) >= 36 {
			switch common.BytesToAddress(data[4:36]) {
			case rpc.Permit2Address, addrs.Router, addrs.SwapRouterV3:
				return "Uniswap", "Approve"
			}
		}
		return "Wallet", "Approve"
	}
	return "Other", "Contract call"
}

// positionManagerAction names a V4 PositionManager call, looking inside
// multicall for the call that moves liquidity.
func positionManagerAction(data []byte) string {
	const other = "Position call"
	if len(data) < 4 {
		return other
	}
	method, err := v4PosMgrABI.MethodById(data[:4])
	if err != nil {
		return other
	}
	args, err := method.Inputs.Unpack(data[4:])
	if err != nil {
		return other
	}
	switch method.Name {
	case "initializePool":
		return "Create pool"
	case "multicall":
		calls, _ := args[0].([][]byte)
		creates := false
		for _, c := range calls {
			if len(c) >= 4 && bytes.Equal(c[:4], method.ID) {
				continue // never recurse into nested multicalls
			}
			switch a := positionManagerAction(c); a {
			case other:
			case "Create pool":
				creates = true
			case "Add liquidity":
				if creates {
					return "Create pool + add"
				}
				return a
			default:
				return a
			}
		}
		if creates {
			return "Create pool"
		}
	case "modifyLiquidities":
		unlock, _ := args[0].([]byte)
		parts, err := unlockArgs.Unpack(unlock)
		if err != nil {
			return other
		}
		actions, _ := parts[0].([]byte)
		for _, a := range actions {
			switch a { // v4-periphery Actions.sol
			case 0x00, 0x02, 0x04, 0x05: // INCREASE, MINT, and their FROM_DELTAS forms
				return "Add liquidity"
			case 0x01, 0x03: // DECREASE, BURN
				return "Remove liquidity"
			}
		}
	}
	return other
}
