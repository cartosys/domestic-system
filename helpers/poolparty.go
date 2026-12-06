package helpers

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// PoolPartyAddress is the PoolParty ERC-4626 WETH vault (AP shares) on the
// local anvil mainnet fork (http://localhost:8546). It does not exist on
// real mainnet; LoadPoolPartyState reports Deployed=false there.
const PoolPartyAddress = "0xD0b6E88bA07bC67c3F0f36F8E7996bC15c6D8CFA"

var (
	poolPartyBalanceOfSelector      = crypto.Keccak256([]byte("balanceOf(address)"))[:4]
	poolPartyPreviewDepositSelector = crypto.Keccak256([]byte("previewDeposit(uint256)"))[:4]
	poolPartyPreviewRedeemSelector  = crypto.Keccak256([]byte("previewRedeem(uint256)"))[:4]
	poolPartyDepositETHSelector     = crypto.Keccak256([]byte("depositETH(address,uint256)"))[:4]
	poolPartyRedeemETHSelector      = crypto.Keccak256([]byte("redeemETH(uint256,address,uint256)"))[:4]
)

// PoolPartyState is the vault state shown on the Pool Party page for one owner.
type PoolPartyState struct {
	Deployed   bool
	APBalance  *big.Int // AP shares held by owner (18 decimals)
	APValueWei *big.Int // previewRedeem(APBalance): WETH/ETH those shares redeem for
	ETHBalance *big.Int // owner's native ETH balance
}

func ppWord(v *big.Int) []byte { return common.LeftPadBytes(v.Bytes(), 32) }

func ppCallUint(ctx context.Context, client *ethclient.Client, data []byte, name string) (*big.Int, error) {
	to := common.HexToAddress(PoolPartyAddress)
	res, err := client.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(res) < 32 {
		return nil, fmt.Errorf("%s: short response (%d bytes)", name, len(res))
	}
	return new(big.Int).SetBytes(res[:32]), nil
}

// LoadPoolPartyState reads the owner's AP balance, its redeemable value, and
// their ETH balance. Deployed=false (no error) when the active RPC has no
// code at PoolPartyAddress.
func LoadPoolPartyState(client *ethclient.Client, owner common.Address) (PoolPartyState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	var st PoolPartyState
	code, err := client.CodeAt(ctx, common.HexToAddress(PoolPartyAddress), nil)
	if err != nil {
		return st, fmt.Errorf("getCode: %w", err)
	}
	if len(code) == 0 {
		return st, nil
	}
	st.Deployed = true

	if st.APBalance, err = ppCallUint(ctx, client, append(append([]byte{}, poolPartyBalanceOfSelector...), common.LeftPadBytes(owner.Bytes(), 32)...), "balanceOf"); err != nil {
		return st, err
	}
	if st.APValueWei, err = PoolPartyPreviewRedeem(ctx, client, st.APBalance); err != nil {
		return st, err
	}
	if st.ETHBalance, err = client.BalanceAt(ctx, owner, nil); err != nil {
		return st, fmt.Errorf("eth balance: %w", err)
	}
	return st, nil
}

// PoolPartyPreviewDeposit returns the AP shares a deposit of assets wei mints.
func PoolPartyPreviewDeposit(ctx context.Context, client *ethclient.Client, assets *big.Int) (*big.Int, error) {
	return ppCallUint(ctx, client, append(append([]byte{}, poolPartyPreviewDepositSelector...), ppWord(assets)...), "previewDeposit")
}

// PoolPartyPreviewRedeem returns the wei that redeeming shares AP pays out.
func PoolPartyPreviewRedeem(ctx context.Context, client *ethclient.Client, shares *big.Int) (*big.Int, error) {
	return ppCallUint(ctx, client, append(append([]byte{}, poolPartyPreviewRedeemSelector...), ppWord(shares)...), "previewRedeem")
}

// BuildPoolPartyDepositETHCalldata encodes depositETH(receiver, minShares).
func BuildPoolPartyDepositETHCalldata(receiver common.Address, minShares *big.Int) []byte {
	data := append([]byte{}, poolPartyDepositETHSelector...)
	data = append(data, common.LeftPadBytes(receiver.Bytes(), 32)...)
	return append(data, ppWord(minShares)...)
}

// BuildPoolPartyRedeemETHCalldata encodes redeemETH(shares, receiver, minAssets).
func BuildPoolPartyRedeemETHCalldata(shares *big.Int, receiver common.Address, minAssets *big.Int) []byte {
	data := append([]byte{}, poolPartyRedeemETHSelector...)
	data = append(data, ppWord(shares)...)
	data = append(data, common.LeftPadBytes(receiver.Bytes(), 32)...)
	return append(data, ppWord(minAssets)...)
}
