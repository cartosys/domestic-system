package helpers

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// PoolPartyAddress is the first address tried for the PoolParty ERC-4626 WETH
// vault (AP shares) on the local anvil mainnet fork (http://localhost:8546).
// Restarting anvil wipes the vault and a redeploy lands elsewhere, so on anvil
// LoadPoolPartyState searches the fork's blocks when nothing is here. It does
// not exist on real mainnet; LoadPoolPartyState reports Deployed=false there.
const PoolPartyAddress = "0xa22AA0151397de61036bD202309b407d18ea01Ba"

var (
	poolPartyBalanceOfSelector      = crypto.Keccak256([]byte("balanceOf(address)"))[:4]
	poolPartyPreviewDepositSelector = crypto.Keccak256([]byte("previewDeposit(uint256)"))[:4]
	poolPartyPreviewRedeemSelector  = crypto.Keccak256([]byte("previewRedeem(uint256)"))[:4]
	poolPartyDepositETHSelector     = crypto.Keccak256([]byte("depositETH(address,uint256)"))[:4]
	poolPartyRedeemETHSelector      = crypto.Keccak256([]byte("redeemETH(uint256,address,uint256)"))[:4]
	poolPartyNameSelector           = crypto.Keccak256([]byte("name()"))[:4]
	poolPartyAssetSelector          = crypto.Keccak256([]byte("asset()"))[:4]

	poolPartyTransferTopic = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	poolPartySeedReceiver  = common.HexToAddress("0x000000000000000000000000000000000000dEaD")
)

// PoolPartyState is the vault state shown on the Pool Party page for one owner.
type PoolPartyState struct {
	Deployed   bool
	LocalFork  bool           // active RPC is an anvil node
	Vault      common.Address // address the state was read from (zero unless Deployed)
	APBalance  *big.Int       // AP shares held by owner (18 decimals)
	APValueWei *big.Int       // previewRedeem(APBalance): WETH/ETH those shares redeem for
	ETHBalance *big.Int       // owner's native ETH balance
}

func ppWord(v *big.Int) []byte { return common.LeftPadBytes(v.Bytes(), 32) }

func ppCallUint(ctx context.Context, client *ethclient.Client, vault common.Address, data []byte, name string) (*big.Int, error) {
	res, err := client.CallContract(ctx, ethereum.CallMsg{To: &vault, Data: data}, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(res) < 32 {
		return nil, fmt.Errorf("%s: short response (%d bytes)", name, len(res))
	}
	return new(big.Int).SetBytes(res[:32]), nil
}

func isAnvilNode(ctx context.Context, client *ethclient.Client) bool {
	var version string
	err := client.Client().CallContext(ctx, &version, "web3_clientVersion")
	return err == nil && strings.HasPrefix(strings.ToLower(version), "anvil")
}

// resolvePoolPartyVault returns the first known address that has code, else
// (on anvil only) the vault found by findPoolPartyVault. Zero means none.
func resolvePoolPartyVault(ctx context.Context, client *ethclient.Client, anvil bool, known []common.Address) (common.Address, error) {
	for _, addr := range known {
		code, err := client.CodeAt(ctx, addr, nil)
		if err != nil {
			return common.Address{}, fmt.Errorf("getCode: %w", err)
		}
		if len(code) > 0 {
			return addr, nil
		}
	}
	if !anvil {
		return common.Address{}, nil
	}
	vault, err := findPoolPartyVault(ctx, client)
	if err != nil {
		return common.Address{}, fmt.Errorf("vault search: %w", err)
	}
	return vault, nil
}

// findPoolPartyVault returns the newest vault deployed on an anvil node since
// it forked, or zero. The constructor mints the seed shares to 0xdEaD, so each
// deploy leaves a Transfer(0x0, 0xdEaD) log. Only locally mined blocks are
// searched. The name/asset check tells the vault from other tokens; it does
// not prove who deployed it, so never run this against a public network.
func findPoolPartyVault(ctx context.Context, client *ethclient.Client) (common.Address, error) {
	var info struct {
		ForkConfig struct {
			ForkBlockNumber *uint64 `json:"forkBlockNumber"`
		} `json:"forkConfig"`
	}
	if err := client.Client().CallContext(ctx, &info, "anvil_nodeInfo"); err != nil {
		return common.Address{}, fmt.Errorf("anvil_nodeInfo: %w", err)
	}
	latest, err := client.BlockNumber(ctx)
	if err != nil {
		return common.Address{}, fmt.Errorf("block number: %w", err)
	}
	var from uint64
	if info.ForkConfig.ForkBlockNumber != nil {
		from = *info.ForkConfig.ForkBlockNumber + 1
	}
	if from > latest {
		return common.Address{}, nil
	}
	logs, err := client.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from),
		ToBlock:   new(big.Int).SetUint64(latest),
		Topics:    [][]common.Hash{{poolPartyTransferTopic}, {common.Hash{}}, {common.BytesToHash(poolPartySeedReceiver.Bytes())}},
	})
	if err != nil {
		return common.Address{}, fmt.Errorf("getLogs: %w", err)
	}
	for i := len(logs) - 1; i >= 0; i-- {
		if isPoolPartyVault(ctx, client, logs[i].Address) {
			return logs[i].Address, nil
		}
		if err := ctx.Err(); err != nil {
			return common.Address{}, err
		}
	}
	return common.Address{}, nil
}

func isPoolPartyVault(ctx context.Context, client *ethclient.Client, addr common.Address) bool {
	asset, err := client.CallContract(ctx, ethereum.CallMsg{To: &addr, Data: poolPartyAssetSelector}, nil)
	if err != nil || len(asset) != 32 || common.BytesToAddress(asset) != WETHAddress {
		return false
	}
	name, err := client.CallContract(ctx, ethereum.CallMsg{To: &addr, Data: poolPartyNameSelector}, nil)
	const want = "Pool Party"
	// ABI string: offset word, length word, data.
	return err == nil && len(name) >= 96 &&
		new(big.Int).SetBytes(name[32:64]).Cmp(big.NewInt(int64(len(want)))) == 0 &&
		string(name[64:64+len(want)]) == want
}

// LoadPoolPartyState reads the owner's AP balance, its redeemable value, and
// their ETH balance. sessionVault is the vault used earlier this session (zero
// if none): on anvil it is tried before PoolPartyAddress, so a second deploy
// never switches vaults under the user. It is ignored on other nodes, where a
// discovered address means nothing. Deployed=false (no error) when no vault
// is found.
func LoadPoolPartyState(client *ethclient.Client, owner, sessionVault common.Address) (PoolPartyState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	var st PoolPartyState
	st.LocalFork = isAnvilNode(ctx, client)
	known := []common.Address{common.HexToAddress(PoolPartyAddress)}
	if st.LocalFork && sessionVault != (common.Address{}) {
		known = append([]common.Address{sessionVault}, known...)
	}
	vault, err := resolvePoolPartyVault(ctx, client, st.LocalFork, known)
	if err != nil {
		return st, err
	}
	if vault == (common.Address{}) {
		return st, nil
	}
	st.Vault = vault
	st.Deployed = true

	if st.APBalance, err = ppCallUint(ctx, client, vault, append(append([]byte{}, poolPartyBalanceOfSelector...), common.LeftPadBytes(owner.Bytes(), 32)...), "balanceOf"); err != nil {
		return st, err
	}
	if st.APValueWei, err = PoolPartyPreviewRedeem(ctx, client, vault, st.APBalance); err != nil {
		return st, err
	}
	if st.ETHBalance, err = client.BalanceAt(ctx, owner, nil); err != nil {
		return st, fmt.Errorf("eth balance: %w", err)
	}
	return st, nil
}

// PoolPartyPreviewDeposit returns the AP shares a deposit of assets wei mints.
func PoolPartyPreviewDeposit(ctx context.Context, client *ethclient.Client, vault common.Address, assets *big.Int) (*big.Int, error) {
	return ppCallUint(ctx, client, vault, append(append([]byte{}, poolPartyPreviewDepositSelector...), ppWord(assets)...), "previewDeposit")
}

// PoolPartyPreviewRedeem returns the wei that redeeming shares AP pays out.
func PoolPartyPreviewRedeem(ctx context.Context, client *ethclient.Client, vault common.Address, shares *big.Int) (*big.Int, error) {
	return ppCallUint(ctx, client, vault, append(append([]byte{}, poolPartyPreviewRedeemSelector...), ppWord(shares)...), "previewRedeem")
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
