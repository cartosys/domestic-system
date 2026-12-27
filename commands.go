package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"os/exec"
	"strings"
	"time"

	"charm-wallet-tui/config"
	"charm-wallet-tui/helpers"
	"charm-wallet-tui/rpc"
	"charm-wallet-tui/store"
	"charm-wallet-tui/views/uniswap"

	"github.com/atotto/clipboard"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

// -------------------- RPC --------------------

func connectRPC(url string) tea.Cmd {
	return func() tea.Msg {
		result := rpc.Connect(url)
		return rpcConnectedMsg{client: result.Client, err: result.Error}
	}
}

func initLogViewport() tea.Cmd {
	return func() tea.Msg { return logInitMsg{} }
}

// fetchTokenMetadata looks up an ERC-20 contract's symbol/name/decimals/
// totalSupply for the Watched Tokens add/edit form.
func fetchTokenMetadata(client *rpc.Client, addr common.Address) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return tokenMetadataMsg{address: addr, err: fmt.Errorf("no RPC client")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		symbol, name, decimals, totalSupply, err := rpc.FetchERC20Metadata(ctx, client.Client, addr)
		return tokenMetadataMsg{address: addr, symbol: symbol, name: name, decimals: decimals, totalSupply: totalSupply, err: err}
	}
}

// -------------------- TRANSACTION PACKAGING --------------------

// packageTransaction packages an ETH transfer as an EIP-4527 QR payload.
func packageTransaction(fromAddr, toAddr string, ethAmount string, rpcURL string) tea.Cmd {
	return func() tea.Msg {
		amountRat, ok := new(big.Rat).SetString(ethAmount)
		if !ok {
			return packageTransactionMsg{err: fmt.Errorf("invalid amount %q", ethAmount)}
		}
		amountRat.Mul(amountRat, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)))
		amountWei := new(big.Int).Quo(amountRat.Num(), amountRat.Denom())

		urStr, txJSON, err := rpc.PackUnsignedTxEIP4527(
			common.HexToAddress(fromAddr),
			common.HexToAddress(toAddr),
			amountWei, 0, nil, rpcURL,
		)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		summary := fmt.Sprintf("ETH Transfer: %s ETH → %s", ethAmount, toAddr)
		return packageTransactionMsg{txDisplay: summary, txJSON: txJSON, qrData: urStr, format: "EIP-4527"}
	}
}

// packageMaxTransaction packages an ETH transfer of the entire balance minus
// the reserved gas fee. Balance and fees are fetched here, at packaging time,
// so the value and the tx's own fee fields come from the same snapshot.
func packageMaxTransaction(fromAddr, toAddr string, rpcURL string) tea.Cmd {
	return func() tea.Msg {
		from := common.HexToAddress(fromAddr)
		to := common.HexToAddress(toAddr)
		mx, err := rpc.ComputeMaxETHSend(rpcURL, from, to)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		return buildMaxTransactionMsg(from, to, toAddr, mx)
	}
}

// packageMaxQuote packages a max send from an existing quote, so the packaged
// value matches exactly what the Max button put in the amount field.
func packageMaxQuote(fromAddr, toAddr string, mx rpc.MaxETHSend) tea.Cmd {
	return func() tea.Msg {
		return buildMaxTransactionMsg(common.HexToAddress(fromAddr), common.HexToAddress(toAddr), toAddr, mx)
	}
}

func buildMaxTransactionMsg(from, to common.Address, toAddr string, mx rpc.MaxETHSend) packageTransactionMsg {
	urStr, txJSON, err := rpc.BuildUnsignedTxEIP4527(from, to, mx.Value, mx.GasLimit, nil, mx.Params.Nonce, mx.Params.Tip, mx.Params.MaxFee, mx.Params.ChainID)
	if err != nil {
		return packageTransactionMsg{err: err}
	}
	summary := fmt.Sprintf("ETH Transfer (max): %s → %s (gas reserved: %s)", helpers.FormatETH(mx.Value), toAddr, helpers.FormatETH(mx.Fee))
	return packageTransactionMsg{txDisplay: summary, txJSON: txJSON, qrData: urStr, format: "EIP-4527"}
}

// estimateMaxSend computes a preview of the max sendable amount for the send
// popup. toAddr may still be empty/invalid; the zero address (no code) then
// stands in, giving the plain 21000-gas transfer estimate.
func estimateMaxSend(fromAddr, toAddr string, rpcURL string) tea.Cmd {
	return func() tea.Msg {
		to := common.Address{}
		if helpers.IsValidEthAddress(toAddr) {
			to = common.HexToAddress(toAddr)
		}
		mx, err := rpc.ComputeMaxETHSend(rpcURL, common.HexToAddress(fromAddr), to)
		if err != nil {
			return sendMaxPreviewMsg{err: err}
		}
		return sendMaxPreviewMsg{mx: mx, to: toAddr}
	}
}

// packageSwapTransaction packages a Uniswap V2 swap as an EIP-4527 QR payload.
// chainID picks the network-appropriate router/WETH addresses (mainnet vs Sepolia).
// When the ERC-20 allowance is insufficient an approve tx is packaged at nonce N
// and the swap tx at nonce N+1 so both can be pre-signed in sequence.
func packageSwapTransaction(client *rpc.Client, fromAddr string, fromToken, toToken uniswap.TokenOption, amountIn string, amountOutMin *big.Int, rpcURL string, chainID *big.Int, unlimitedApproval bool) tea.Cmd {
	return func() tea.Msg {
		addrs := helpers.UniswapAddressesForChain(chainID)
		routerAddress := addrs.Router
		wethAddress := addrs.WETH
		fromAddress := common.HexToAddress(fromAddr)

		amountFloat := new(big.Float)
		amountFloat.SetString(amountIn)
		multiplier := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(fromToken.Decimals)), nil))
		amountInBig, _ := new(big.Float).Mul(amountFloat, multiplier).Int(nil)

		outDecimals := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(toToken.Decimals)), nil)
		minOutHuman := new(big.Float).Quo(new(big.Float).SetInt(amountOutMin), new(big.Float).SetInt(outDecimals)).Text('f', 6)

		calldata := buildSwapCalldata(fromToken, toToken, fromAddress, amountInBig, amountOutMin, wethAddress, int64(time.Now().Unix()+1200))
		txValue := big.NewInt(0)
		if fromToken.IsETH {
			txValue = amountInBig
		}

		// Check allowance for ERC-20 input tokens. Treat any RPC error as
		// "allowance unknown" and include an approve step to be safe.
		needsApprove := false
		if !fromToken.IsETH && client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			allowance, err := rpc.ERC20Allowance(ctx, client, fromToken.Address, fromAddress, routerAddress)
			cancel()
			if err != nil || allowance.Cmp(amountInBig) < 0 {
				needsApprove = true
			}
		}

		p, err := rpc.FetchTxParams(rpcURL, fromAddress)
		if err != nil {
			return packageTransactionMsg{err: err}
		}

		swapNonce := p.Nonce
		var approveQRData, approveJSON string
		if needsApprove {
			approveCalldata := buildApproveCalldata(routerAddress, approveAmount(amountInBig, unlimitedApproval))
			approveQRData, approveJSON, err = rpc.BuildUnsignedTxEIP4527(fromAddress, fromToken.Address, big.NewInt(0), 60000, approveCalldata, p.Nonce, p.Tip, p.MaxFee, p.ChainID)
			if err != nil {
				return packageTransactionMsg{err: err}
			}
			swapNonce = p.Nonce + 1
		}

		urStr, txJSON, err := rpc.BuildUnsignedTxEIP4527(fromAddress, routerAddress, txValue, 200000, calldata, swapNonce, p.Tip, p.MaxFee, p.ChainID)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		summary := fmt.Sprintf("Uniswap V2 Swap: %s %s → %s (min %s)\nRouter: %s",
			amountIn, fromToken.Symbol, toToken.Symbol, minOutHuman, routerAddress.Hex())
		return packageTransactionMsg{txDisplay: summary, txJSON: txJSON, qrData: urStr, format: "EIP-4527", approvals: singleApproval(fromToken.Symbol+" → router", approveQRData, approveJSON)}
	}
}

// packageTerraClaimTx packages a Terra Nullius claim as an EIP-4527 QR payload.
func packageTerraClaimTx(fromAddr, message, rpcURL string) tea.Cmd {
	return func() tea.Msg {
		calldata := helpers.BuildTerraClaimCalldata(message)
		urStr, txJSON, err := rpc.PackUnsignedTxEIP4527(
			common.HexToAddress(fromAddr),
			common.HexToAddress(helpers.TerraContractAddress),
			big.NewInt(0), 0, calldata, rpcURL,
		)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		summary := fmt.Sprintf("Terra Nullius claim: \"%s\"\nContract: %s", message, helpers.TerraContractAddress)
		return packageTransactionMsg{txDisplay: summary, txJSON: txJSON, qrData: urStr, format: "EIP-4527"}
	}
}

// -------------------- SIGNED TX BROADCAST --------------------

// broadcastSignedTx relays a pasted, pre-signed raw transaction to the
// connected RPC endpoint via eth_sendRawTransaction.
// The activity row is saved here rather than on the message, which is dropped
// if the user closes the dialog first.
func broadcastSignedTx(client *rpc.Client, s *store.Store, decoded rpc.DecodedSignedTx, rawHex string) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return signedTxBroadcastMsg{err: fmt.Errorf("no RPC client")}
		}
		hash, err := rpc.SendRawTransaction(client, rawHex)
		if err != nil || s == nil {
			return signedTxBroadcastMsg{txHash: hash, err: err}
		}
		var to *common.Address
		if decoded.To != "" {
			a := common.HexToAddress(decoded.To)
			to = &a
		}
		dapp, action := helpers.ClassifyTx(client.DetectedChainID, to, decoded.Data)
		saveErr := s.SavePendingActivity(store.Activity{
			TxHash: common.HexToHash(hash), Network: client.Network, Wallet: common.HexToAddress(decoded.From),
			Dapp: dapp, Action: action, CreatedAt: time.Now(),
		})
		return signedTxBroadcastMsg{txHash: hash, saveErr: saveErr}
	}
}

// pollTxOnChain checks whether a broadcast transaction has been mined yet.
func pollTxOnChain(client *rpc.Client, txHash string) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return signedTxPollResultMsg{err: fmt.Errorf("no RPC client")}
		}
		info, found, err := rpc.GetTransactionOnChain(client, common.HexToHash(txHash))
		return signedTxPollResultMsg{info: info, found: found, err: err}
	}
}

// pasteTxCountdownTick fires once a second to drive the on-chain poll countdown.
func pasteTxCountdownTick() tea.Cmd {
	return tea.Tick(1*time.Second, func(time.Time) tea.Msg {
		return signedTxCountdownTickMsg{}
	})
}

// abiEncodeUint256 ABI-encodes a *big.Int as a 32-byte uint256.
func abiEncodeUint256(v *big.Int) []byte {
	b := make([]byte, 32)
	copy(b[32-len(v.Bytes()):], v.Bytes())
	return b
}

// abiEncodeAddress ABI-encodes a common.Address as a 32-byte padded value.
func abiEncodeAddress(addr common.Address) []byte {
	b := make([]byte, 32)
	copy(b[12:], addr[:])
	return b
}

// buildApproveCalldata ABI-encodes approve(spender, amount) for an ERC-20 token.
// Selector 0x095ea7b3: approve(address,uint256)
func buildApproveCalldata(spender common.Address, amount *big.Int) []byte {
	var d []byte
	d = append(d, 0x09, 0x5e, 0xa7, 0xb3)
	d = append(d, abiEncodeAddress(spender)...)
	d = append(d, abiEncodeUint256(amount)...)
	return d
}

// buildSwapCalldata builds ABI-encoded calldata for the appropriate Uniswap V2 swap function.
func buildSwapCalldata(fromToken, toToken uniswap.TokenOption, to common.Address, amountIn, amountOutMin *big.Int, weth common.Address, deadline int64) []byte {
	dl := big.NewInt(deadline)
	if fromToken.IsETH {
		// swapExactETHForTokens — selector 0x7ff36ab5
		var d []byte
		d = append(d, 0x7f, 0xf3, 0x6a, 0xb5)
		d = append(d, abiEncodeUint256(amountOutMin)...)
		d = append(d, abiEncodeUint256(big.NewInt(128))...)
		d = append(d, abiEncodeAddress(to)...)
		d = append(d, abiEncodeUint256(dl)...)
		d = append(d, abiEncodeUint256(big.NewInt(2))...)
		d = append(d, abiEncodeAddress(weth)...)
		d = append(d, abiEncodeAddress(toToken.Address)...)
		return d
	}
	if toToken.IsETH {
		// swapExactTokensForETH — selector 0x18cbafe5
		var d []byte
		d = append(d, 0x18, 0xcb, 0xaf, 0xe5)
		d = append(d, abiEncodeUint256(amountIn)...)
		d = append(d, abiEncodeUint256(amountOutMin)...)
		d = append(d, abiEncodeUint256(big.NewInt(160))...)
		d = append(d, abiEncodeAddress(to)...)
		d = append(d, abiEncodeUint256(dl)...)
		d = append(d, abiEncodeUint256(big.NewInt(2))...)
		d = append(d, abiEncodeAddress(fromToken.Address)...)
		d = append(d, abiEncodeAddress(weth)...)
		return d
	}
	// swapExactTokensForTokens — selector 0x38ed1739
	var d []byte
	d = append(d, 0x38, 0xed, 0x17, 0x39)
	d = append(d, abiEncodeUint256(amountIn)...)
	d = append(d, abiEncodeUint256(amountOutMin)...)
	d = append(d, abiEncodeUint256(big.NewInt(160))...)
	d = append(d, abiEncodeAddress(to)...)
	d = append(d, abiEncodeUint256(dl)...)
	d = append(d, abiEncodeUint256(big.NewInt(2))...)
	d = append(d, abiEncodeAddress(fromToken.Address)...)
	d = append(d, abiEncodeAddress(toToken.Address)...)
	return d
}

// packageSwapTransactionV3 packages a Uniswap V3 exactInputSingle swap as an EIP-4527 QR payload.
// fee is the pool fee tier in hundredths of a bip (e.g. 10000 = 1%, 3000 = 0.3%).
// When the ERC-20 allowance is insufficient an approve tx is packaged at nonce N
// and the swap tx at nonce N+1 so both can be pre-signed in sequence.
func packageSwapTransactionV3(client *rpc.Client, fromAddr string, fromToken, toToken uniswap.TokenOption, fee uint32, amountIn string, amountOutMin *big.Int, rpcURL string, chainID *big.Int, unlimitedApproval bool) tea.Cmd {
	return func() tea.Msg {
		addrs := helpers.UniswapAddressesForChain(chainID)
		routerAddress := addrs.SwapRouterV3
		fromAddress := common.HexToAddress(fromAddr)

		amountFloat := new(big.Float)
		amountFloat.SetString(amountIn)
		multiplier := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(fromToken.Decimals)), nil))
		amountInBig, _ := new(big.Float).Mul(amountFloat, multiplier).Int(nil)

		outDecimals := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(toToken.Decimals)), nil)
		minOutHuman := new(big.Float).Quo(new(big.Float).SetInt(amountOutMin), new(big.Float).SetInt(outDecimals)).Text('f', 6)

		calldata := buildV3SwapCalldata(fromToken, toToken, fromAddress, amountInBig, amountOutMin, addrs.WETH, fee)
		txValue := big.NewInt(0)
		if fromToken.IsETH {
			txValue = amountInBig
		}

		// Check allowance for ERC-20 input tokens. Treat any RPC error as
		// "allowance unknown" and include an approve step to be safe.
		needsApprove := false
		if !fromToken.IsETH && client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			allowance, err := rpc.ERC20Allowance(ctx, client, fromToken.Address, fromAddress, routerAddress)
			cancel()
			if err != nil || allowance.Cmp(amountInBig) < 0 {
				needsApprove = true
			}
		}

		p, err := rpc.FetchTxParams(rpcURL, fromAddress)
		if err != nil {
			return packageTransactionMsg{err: err}
		}

		swapNonce := p.Nonce
		var approveQRData, approveJSON string
		if needsApprove {
			approveCalldata := buildApproveCalldata(routerAddress, approveAmount(amountInBig, unlimitedApproval))
			approveQRData, approveJSON, err = rpc.BuildUnsignedTxEIP4527(fromAddress, fromToken.Address, big.NewInt(0), 60000, approveCalldata, p.Nonce, p.Tip, p.MaxFee, p.ChainID)
			if err != nil {
				return packageTransactionMsg{err: err}
			}
			swapNonce = p.Nonce + 1
		}

		urStr, txJSON, err := rpc.BuildUnsignedTxEIP4527(fromAddress, routerAddress, txValue, 200000, calldata, swapNonce, p.Tip, p.MaxFee, p.ChainID)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		feeLabel := fmt.Sprintf("%.2f%%", float64(fee)/10000.0)
		summary := fmt.Sprintf("Uniswap V3 Swap (%s): %s %s → %s (min %s)\nRouter: %s",
			feeLabel, amountIn, fromToken.Symbol, toToken.Symbol, minOutHuman, routerAddress.Hex())
		return packageTransactionMsg{txDisplay: summary, txJSON: txJSON, qrData: urStr, format: "EIP-4527", approvals: singleApproval(fromToken.Symbol+" → router", approveQRData, approveJSON)}
	}
}

// buildV3SwapCalldata ABI-encodes exactInputSingle for SwapRouter02.
// Selector 0x04e45aaf: exactInputSingle((address,address,uint24,address,uint256,uint256,uint160))
// SwapRouter02 omits the deadline field present in SwapRouter v1.
func buildV3SwapCalldata(fromToken, toToken uniswap.TokenOption, to common.Address, amountIn, amountOutMin *big.Int, weth common.Address, fee uint32) []byte {
	tokenIn := fromToken.Address
	tokenOut := toToken.Address
	if fromToken.IsETH {
		tokenIn = weth
	}
	if toToken.IsETH {
		tokenOut = weth
	}

	var d []byte
	d = append(d, 0x04, 0xe4, 0x5a, 0xaf) // exactInputSingle selector
	d = append(d, abiEncodeAddress(tokenIn)...)
	d = append(d, abiEncodeAddress(tokenOut)...)
	d = append(d, abiEncodeUint256(new(big.Int).SetUint64(uint64(fee)))...)
	d = append(d, abiEncodeAddress(to)...)
	d = append(d, abiEncodeUint256(amountIn)...)
	d = append(d, abiEncodeUint256(amountOutMin)...)
	d = append(d, abiEncodeUint256(big.NewInt(0))...) // sqrtPriceLimitX96 = 0 (no limit)
	return d
}

// -------------------- UNISWAP V4 SWAP PACKAGING --------------------
//
// [VERIFY] Everything in this section encodes calldata against Uniswap's
// Universal Router V4_SWAP path. The action-ID bytes (0x06/0x0c/0x0f) and the
// V4_SWAP command byte (0x10) are cross-checked against Uniswap's official
// GitHub source (Commands.sol, Actions.sol) as of this writing. The
// ExactInputSingleParams struct shape (including a minHopPriceX36 field) is
// taken from the same source's current main branch — since Solidity ABI
// encoding is offset-sensitive, if the specific deployed bytecode at
// helpers.UniswapNetworkAddresses.UniversalRouter predates that field, this
// encoding will not match what the contract expects and the resulting
// unsigned tx will fail on execution (it is never auto-broadcast — the user
// reviews/signs it — so this is a functional-correctness risk, not a
// fund-loss one, but it must be confirmed against the deployed contract's
// verified source on Etherscan before being trusted as correct).

const v4SwapEncodingABI = `[
  {
    "inputs": [{
      "name": "params", "type": "tuple",
      "components": [
        {"name": "poolKey", "type": "tuple", "components": [
          {"name": "currency0", "type": "address"},
          {"name": "currency1", "type": "address"},
          {"name": "fee", "type": "uint24"},
          {"name": "tickSpacing", "type": "int24"},
          {"name": "hooks", "type": "address"}
        ]},
        {"name": "zeroForOne", "type": "bool"},
        {"name": "amountIn", "type": "uint128"},
        {"name": "amountOutMinimum", "type": "uint128"},
        {"name": "minHopPriceX36", "type": "uint256"},
        {"name": "hookData", "type": "bytes"}
      ]
    }],
    "name": "encodeExactInputSingle",
    "outputs": [], "stateMutability": "pure", "type": "function"
  },
  {
    "inputs": [
      {"name": "currency", "type": "address"},
      {"name": "amount", "type": "uint256"}
    ],
    "name": "encodeCurrencyAmount",
    "outputs": [], "stateMutability": "pure", "type": "function"
  },
  {
    "inputs": [
      {"name": "actions", "type": "bytes"},
      {"name": "params", "type": "bytes[]"}
    ],
    "name": "encodeActionsParams",
    "outputs": [], "stateMutability": "pure", "type": "function"
  },
  {
    "inputs": [
      {"name": "commands", "type": "bytes"},
      {"name": "inputs", "type": "bytes[]"},
      {"name": "deadline", "type": "uint256"}
    ],
    "name": "execute",
    "outputs": [], "stateMutability": "nonpayable", "type": "function"
  }
]`

// v4ActionSwapExactInSingle, v4ActionSettleAll, v4ActionTakeAll are Actions.sol
// action IDs (Uniswap/v4-periphery). v4CommandV4Swap is Commands.sol's V4_SWAP
// command ID (Uniswap/universal-router).
const (
	v4ActionSwapExactInSingle = 0x06
	v4ActionSettleAll         = 0x0c
	v4ActionTakeAll           = 0x0f
	v4CommandV4Swap           = 0x10
)

// v4CurrencyForToken returns the V4 Currency (an address, zero for native ETH)
// for a swap token, matching the zero-address-means-native convention already
// used throughout this codebase's V4 code (helpers/uniswap_v4_listener.go).
func v4CurrencyForToken(t uniswap.TokenOption) common.Address {
	if t.IsETH {
		return common.Address{}
	}
	return t.Address
}

// packStripSelector packs args against method in parsedABI and strips the
// leading 4-byte method selector, yielding the raw abi.encode(...) bytes a
// Solidity contract's abi.encode(struct) / abi.encode(a, b) would produce —
// there is no method selector for those (only real external function calls
// have one), so v4SwapEncodingABI's helper "functions" exist purely to reuse
// go-ethereum's struct/dynamic-array ABI packing instead of hand-deriving
// offsets, matching the same approach already used for V4Quoter's calldata
// (helpers/uniswap_v4_quote.go) where a nested dynamic bytes field made
// manual packing error-prone.
func packStripSelector(parsedABI *abi.ABI, method string, args ...interface{}) ([]byte, error) {
	packed, err := parsedABI.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	return packed[4:], nil
}

// buildV4SwapCalldata ABI-encodes a Universal Router execute() call carrying
// a single V4_SWAP command: SWAP_EXACT_IN_SINGLE, then SETTLE_ALL (pay the
// input) and TAKE_ALL (receive the output) — the standard V4 single-hop
// exact-input swap pattern.
func buildV4SwapCalldata(fromToken, toToken uniswap.TokenOption, key helpers.V4PoolKey, amountIn, amountOutMin *big.Int, deadline int64, permitInput []byte) ([]byte, error) {
	parsedABI, err := abi.JSON(strings.NewReader(v4SwapEncodingABI))
	if err != nil {
		return nil, fmt.Errorf("parse V4 swap encoding ABI: %w", err)
	}

	tokenIn := v4CurrencyForToken(fromToken)
	tokenOut := v4CurrencyForToken(toToken)
	zeroForOne := tokenIn == key.Currency0

	swapParams, err := packStripSelector(&parsedABI, "encodeExactInputSingle", struct {
		PoolKey struct {
			Currency0   common.Address
			Currency1   common.Address
			Fee         *big.Int
			TickSpacing *big.Int
			Hooks       common.Address
		}
		ZeroForOne       bool
		AmountIn         *big.Int
		AmountOutMinimum *big.Int
		MinHopPriceX36   *big.Int
		HookData         []byte
	}{
		PoolKey: struct {
			Currency0   common.Address
			Currency1   common.Address
			Fee         *big.Int
			TickSpacing *big.Int
			Hooks       common.Address
		}{
			Currency0:   key.Currency0,
			Currency1:   key.Currency1,
			Fee:         new(big.Int).SetUint64(uint64(key.Fee)),
			TickSpacing: big.NewInt(int64(key.TickSpacing)),
			Hooks:       key.Hooks,
		},
		ZeroForOne:       zeroForOne,
		AmountIn:         amountIn,
		AmountOutMinimum: amountOutMin,
		MinHopPriceX36:   big.NewInt(0), // no additional per-hop price floor beyond amountOutMinimum
		HookData:         []byte{},
	})
	if err != nil {
		return nil, fmt.Errorf("encode ExactInputSingleParams: %w", err)
	}

	settleParams, err := packStripSelector(&parsedABI, "encodeCurrencyAmount", tokenIn, amountIn)
	if err != nil {
		return nil, fmt.Errorf("encode SETTLE_ALL params: %w", err)
	}
	takeParams, err := packStripSelector(&parsedABI, "encodeCurrencyAmount", tokenOut, amountOutMin)
	if err != nil {
		return nil, fmt.Errorf("encode TAKE_ALL params: %w", err)
	}

	actions := []byte{v4ActionSwapExactInSingle, v4ActionSettleAll, v4ActionTakeAll}
	v4SwapInput, err := packStripSelector(&parsedABI, "encodeActionsParams", actions, [][]byte{swapParams, settleParams, takeParams})
	if err != nil {
		return nil, fmt.Errorf("encode actions/params: %w", err)
	}

	// With a Permit2 signature, PERMIT2_PERMIT runs first in the same tx so
	// the swap's Permit2 pull is authorized for exactly this amount.
	commands := []byte{v4CommandV4Swap}
	inputs := [][]byte{v4SwapInput}
	if permitInput != nil {
		commands = []byte{helpers.URCommandPermit2Permit, v4CommandV4Swap}
		inputs = [][]byte{permitInput, v4SwapInput}
	}
	calldata, err := parsedABI.Pack("execute", commands, inputs, big.NewInt(deadline))
	if err != nil {
		return nil, fmt.Errorf("encode execute(): %w", err)
	}
	return calldata, nil
}

// v4Spend is one ERC20 amount a V4 action pulls from the wallet via Permit2.
type v4Spend struct {
	tok    uniswap.TokenOption
	amount *big.Int
}

// v4Action is a V4 swap or position mint waiting on its approvals and
// Permit2 signature. prepareV4Action works out what it needs;
// finalizeV4Action packages it.
type v4Action struct {
	label     string // "Swap" or "Mint"
	from      common.Address
	rpcURL    string
	chainID   *big.Int
	unlimited bool           // ERC20→Permit2 approvals at MaxUint256 instead of the exact amount
	spender   common.Address // Universal Router (swap) or PositionManager (mint)
	spends    []v4Spend      // ERC20s pulled through Permit2 (native ETH is sent as value)
	value     *big.Int
	summary   string

	swapFrom, swapTo uniswap.TokenOption
	swapKey          helpers.V4PoolKey
	swapAmountIn     *big.Int
	swapAmountOutMin *big.Int

	mint helpers.V4MintParams
}

// permit2Window bounds both a Permit2 signature's validity (sigDeadline) and
// the allowance it grants (expiration).
const permit2Window = 30 * time.Minute

// prepareV4Action reads, for each ERC20 the action spends, its allowance to
// Permit2 (on-chain approval needed if short) and Permit2's allowance to the
// spender (signature needed if short or expiring), with Permit2's nonce for
// the signature. RPC errors fail loud rather than guessing.
func prepareV4Action(client *rpc.Client, a v4Action) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return v4PrepMsg{err: fmt.Errorf("no RPC client connected")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		chainID := a.chainID
		if chainID == nil {
			id, err := client.ChainID(ctx)
			if err != nil {
				return v4PrepMsg{err: fmt.Errorf("read chain ID: %w", err)}
			}
			chainID = id
		}
		msg := v4PrepMsg{action: a}
		now := time.Now()
		var details []helpers.Permit2Details
		for _, sp := range a.spends {
			allowance, err := rpc.ERC20Allowance(ctx, client, sp.tok.Address, a.from, rpc.Permit2Address)
			if err != nil {
				return v4PrepMsg{err: fmt.Errorf("read %s allowance to Permit2: %w", sp.tok.Symbol, err)}
			}
			if allowance.Cmp(sp.amount) < 0 {
				msg.erc20Approvals = append(msg.erc20Approvals, sp)
			}
			amt, exp, nonce, err := rpc.Permit2Allowance(ctx, client, sp.tok.Address, a.from, a.spender)
			if err != nil {
				return v4PrepMsg{err: fmt.Errorf("read Permit2 allowance for %s: %w", sp.tok.Symbol, err)}
			}
			if amt.Cmp(sp.amount) >= 0 && exp > uint64(now.Unix())+60 {
				continue // an unexpired Permit2 allowance already covers this spend
			}
			details = append(details, helpers.Permit2Details{
				Token: sp.tok.Address, Amount: sp.amount,
				Expiration: uint64(now.Add(permit2Window).Unix()), Nonce: nonce,
			})
		}
		if len(details) > 0 {
			r := &helpers.Permit2Request{ChainID: chainID, Details: details, Spender: a.spender,
				SigDeadline: big.NewInt(now.Add(permit2Window).Unix())}
			j, err := r.TypedDataJSON()
			if err != nil {
				return v4PrepMsg{err: fmt.Errorf("build Permit2 typed data: %w", err)}
			}
			msg.permit, msg.permitJSON = r, j
		}
		return msg
	}
}

// finalizeV4Action packages the ERC20→Permit2 approvals the action needs
// (exact or unlimited per the toggle) and the action tx with the Permit2
// signature embedded, on consecutive nonces. sig is nil when prep.permit is.
func finalizeV4Action(client *rpc.Client, prep v4PrepMsg, sig []byte) tea.Cmd {
	return func() tea.Msg {
		a := prep.action
		deadline := time.Now().Add(20 * time.Minute).Unix()
		var calldata []byte
		var err error
		if a.label == "Swap" {
			var permitInput []byte
			if prep.permit != nil {
				if permitInput, err = prep.permit.EncodeURPermit2Permit(sig); err != nil {
					return packageTransactionMsg{err: fmt.Errorf("encode Permit2 permit: %w", err)}
				}
			}
			calldata, err = buildV4SwapCalldata(a.swapFrom, a.swapTo, a.swapKey, a.swapAmountIn, a.swapAmountOutMin, deadline, permitInput)
		} else {
			p := a.mint
			p.Owner = a.from
			if prep.permit != nil {
				if p.PermitCalldata, err = prep.permit.EncodePositionManagerPermit(a.from, sig); err != nil {
					return packageTransactionMsg{err: fmt.Errorf("encode Permit2 permit: %w", err)}
				}
			}
			calldata, err = helpers.BuildV4MintCalldata(p, big.NewInt(deadline))
		}
		if err != nil {
			return packageTransactionMsg{err: err}
		}

		if prep.permit != nil {
			if err := simulatePermit2(client, a.from, prep.permit, sig); err != nil {
				return packageTransactionMsg{err: err}
			}
		}

		tp, err := rpc.FetchTxParams(a.rpcURL, a.from)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		nonce := tp.Nonce
		var approvals []approvalTx
		for _, sp := range prep.erc20Approvals {
			amt := approveAmount(sp.amount, a.unlimited)
			label := fmt.Sprintf("%s.approve(Permit2, %s %s)", sp.tok.Symbol, formatUnits(amt, sp.tok.Decimals), sp.tok.Symbol)
			if a.unlimited {
				label = fmt.Sprintf("%s.approve(Permit2, unlimited)", sp.tok.Symbol)
			}
			qr, js, err := rpc.BuildUnsignedTxEIP4527(a.from, sp.tok.Address, big.NewInt(0), 80000,
				buildApproveCalldata(rpc.Permit2Address, amt), nonce, tp.Tip, tp.MaxFee, tp.ChainID)
			if err != nil {
				return packageTransactionMsg{err: err}
			}
			approvals = append(approvals, approvalTx{label: label, qrData: qr, json: js})
			nonce++
		}

		// With an approval still unsigned the action would revert in
		// simulation, so estimate only when none is pending; the permit
		// itself runs inside the tx, so it simulates fine.
		gas := uint64(350000)
		if a.label != "Swap" {
			gas = 650000
		}
		if len(approvals) == 0 {
			est, err := rpc.EstimateGasWithBuffer(a.rpcURL, a.from, a.spender, a.value, calldata)
			if err != nil {
				return packageTransactionMsg{err: fmt.Errorf("%s simulation failed: %w", strings.ToLower(a.label), err)}
			}
			gas = est
		}
		qr, js, err := rpc.BuildUnsignedTxEIP4527(a.from, a.spender, a.value, gas, calldata, nonce, tp.Tip, tp.MaxFee, tp.ChainID)
		if err != nil {
			return packageTransactionMsg{err: err}
		}

		summary := a.summary
		if prep.permit != nil {
			var parts []string
			for _, d := range prep.permit.Details {
				for _, sp := range a.spends {
					if sp.tok.Address == d.Token {
						parts = append(parts, formatUnits(d.Amount, sp.tok.Decimals)+" "+sp.tok.Symbol)
					}
				}
			}
			summary += fmt.Sprintf("\nPermit2 signature: %s, expires %s", strings.Join(parts, " + "),
				time.Unix(prep.permit.SigDeadline.Int64(), 0).Format("15:04"))
		}
		summary += "\nSpender: " + a.spender.Hex()
		return packageTransactionMsg{txDisplay: summary, txJSON: js, qrData: qr, format: "EIP-4527", approvals: approvals, actionLabel: a.label}
	}
}

// packageRemoveLiquidity packages one PositionManager tx that removes all of
// pos's liquidity plus its uncollected fees, burns the NFT and pays both
// currencies to from. Mins are the principal at the current price −0.5%.
func packageRemoveLiquidity(rpcURL string, chainID *big.Int, from common.Address, pos helpers.LiquidityPosition) tea.Cmd {
	return func() tea.Msg {
		key := helpers.V4PoolKey{Currency0: pos.Token0, Currency1: pos.Token1, Fee: pos.Fee, TickSpacing: pos.TickSpacing, Hooks: pos.Hooks}
		st, err := helpers.CheckV4Pool(rpcURL, key)
		if err != nil {
			return packageTransactionMsg{err: fmt.Errorf("read pool price: %w", err)}
		}
		if !st.Exists {
			return packageTransactionMsg{err: fmt.Errorf("pool for position #%s is not initialized", pos.TokenID)}
		}
		amt0, amt1 := helpers.AmountsForLiquidity(st.SqrtPriceX96,
			helpers.SqrtPriceAtTick(pos.TickLower), helpers.SqrtPriceAtTick(pos.TickUpper), pos.Liquidity)
		min := func(x *big.Int) *big.Int {
			return new(big.Int).Div(new(big.Int).Mul(x, big.NewInt(995)), big.NewInt(1000))
		}
		deadline := time.Now().Add(20 * time.Minute).Unix()
		calldata, err := helpers.BuildV4BurnCalldata(pos.TokenID, min(amt0), min(amt1), key, from, big.NewInt(deadline))
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		posMgr := helpers.UniswapAddressesForChain(chainID).V4PositionManager
		tp, err := rpc.FetchTxParams(rpcURL, from)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		gas, err := rpc.EstimateGasWithBuffer(rpcURL, from, posMgr, big.NewInt(0), calldata)
		if err != nil {
			return packageTransactionMsg{err: fmt.Errorf("remove liquidity simulation failed: %w", err)}
		}
		qr, js, err := rpc.BuildUnsignedTxEIP4527(from, posMgr, big.NewInt(0), gas, calldata, tp.Nonce, tp.Tip, tp.MaxFee, tp.ChainID)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		s0, s1 := pos.Token0Symbol, pos.Token1Symbol
		summary := fmt.Sprintf("Uniswap V4 Remove liquidity — position #%s (%s/%s %.2f%%)\nWithdraw ≈ %s %s + %s %s (min −0.5%%)",
			pos.TokenID, s0, s1, float64(pos.Fee)/10000,
			formatUnits(amt0, pos.Token0Decimals), s0, formatUnits(amt1, pos.Token1Decimals), s1)
		if pos.HasPoolState {
			summary += fmt.Sprintf("\nPlus uncollected fees ≈ %s %s + %s %s",
				formatUnits(pos.TokensOwed0, pos.Token0Decimals), s0, formatUnits(pos.TokensOwed1, pos.Token1Decimals), s1)
		}
		summary += "\nBurns the position NFT. Recipient: " + from.Hex()
		return packageTransactionMsg{txDisplay: summary, txJSON: js, qrData: qr, format: "EIP-4527", actionLabel: "Remove liquidity"}
	}
}

// checkCreatePool reads whether the V4 pool for key is initialized and, when
// it isn't, suggests a starting price from the deepest existing pool of the
// same pair (helpers.V4ReferencePrice).
func checkCreatePool(rpcURL string, key helpers.V4PoolKey, decimals0, decimals1 uint8) tea.Cmd {
	return func() tea.Msg {
		st, err := helpers.CheckV4Pool(rpcURL, key)
		if err != nil {
			return createPoolCheckMsg{key: key, state: st, err: err}
		}
		msg := createPoolCheckMsg{key: key, state: st}
		if !st.Exists {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			msg.refPrice, msg.refSource, _ = helpers.V4ReferencePrice(ctx, rpcURL, key, decimals0, decimals1)
		}
		return msg
	}
}

// fetchCreatePoolBalances loads the owner's balances of the pair (native ETH
// via the wallet ETH balance, ERC20s via balanceOf).
func fetchCreatePoolBalances(client *rpc.Client, owner string, t0, t1 uniswap.TokenOption) tea.Cmd {
	return func() tea.Msg {
		var watch []rpc.WatchedToken
		for _, t := range []uniswap.TokenOption{t0, t1} {
			if !t.IsETH {
				watch = append(watch, rpc.WatchedToken{Symbol: t.Symbol, Decimals: t.Decimals, Address: t.Address})
			}
		}
		d := rpc.LoadWalletDetails(client, common.HexToAddress(owner), watch)
		msg := createPoolBalancesMsg{owner: owner, token0: t0.Address, token1: t1.Address}
		if d.ErrMessage != "" {
			msg.err = errors.New(d.ErrMessage)
			return msg
		}
		bal := func(t uniswap.TokenOption) *big.Int {
			if t.IsETH {
				return d.EthWei
			}
			for _, tb := range d.Tokens {
				if tb.Address == t.Address {
					return tb.Balance
				}
			}
			return big.NewInt(0) // LoadWalletDetails omits zero balances
		}
		msg.bal0, msg.bal1 = bal(t0), bal(t1)
		return msg
	}
}

// clearAnvilDelegation removes an EIP-7702 delegation from addr, only when the
// node identifies itself as anvil (a local fork). Anvil's default accounts
// have public keys, so on a mainnet fork they inherit hostile sweeper
// delegations that make Permit2 reject their signatures. anvil_setCode only
// edits local fork state; any other node is left untouched.
func clearAnvilDelegation(client *rpc.Client, address string) tea.Cmd {
	if client == nil || !common.IsHexAddress(address) {
		return nil
	}
	addr := common.HexToAddress(address)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		raw := client.Client.Client()
		var version string
		if err := raw.CallContext(ctx, &version, "web3_clientVersion"); err != nil || !strings.HasPrefix(strings.ToLower(version), "anvil") {
			return anvilDelegationClearedMsg{addr: addr}
		}
		code, err := client.CodeAt(ctx, addr, nil)
		if err != nil || len(code) != 23 || !bytes.HasPrefix(code, []byte{0xef, 0x01, 0x00}) {
			return anvilDelegationClearedMsg{addr: addr, err: err}
		}
		msg := anvilDelegationClearedMsg{addr: addr, delegate: common.BytesToAddress(code[3:])}
		if msg.err = raw.CallContext(ctx, nil, "anvil_setCode", addr, "0x"); msg.err == nil {
			msg.cleared = true
		}
		return msg
	}
}

// simulatePermit2 eth_calls Permit2.permit with the signature, so a
// signature the chain would reject fails here rather than as a reverted
// swap/mint. It needs no token allowance, so it works even while an ERC20
// approval step is still unsigned. Signers with contract code (EIP-7702
// delegation or a smart wallet) are validated by Permit2 through EIP-1271
// against that code instead of ecrecover, which is the usual cause.
func simulatePermit2(client *rpc.Client, owner common.Address, permit *helpers.Permit2Request, sig []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	data, err := permit.EncodePermit2Permit(owner, sig)
	if err != nil {
		return fmt.Errorf("encode Permit2 permit: %w", err)
	}
	if _, err = client.CallContract(ctx, ethereum.CallMsg{From: owner, To: &rpc.Permit2Address, Data: data}, nil); err == nil {
		return nil
	}
	hint := ""
	if code, cerr := client.CodeAt(ctx, owner, nil); cerr == nil && len(code) > 0 {
		if len(code) == 23 && bytes.HasPrefix(code, []byte{0xef, 0x01, 0x00}) {
			hint = fmt.Sprintf(" — %s has an EIP-7702 delegation to %s, so Permit2 asks that contract (EIP-1271) to validate the signature instead of ecrecover, and it refused",
				owner.Hex(), common.BytesToAddress(code[3:]).Hex())
		} else {
			hint = fmt.Sprintf(" — %s is a contract wallet, so Permit2 validates the signature through its EIP-1271 isValidSignature, which refused it", owner.Hex())
		}
	}
	return fmt.Errorf("Permit2 rejected the signature in simulation: %v%s", err, hint)
}

// singleApproval wraps one packaged approve tx as an approval list (nil when
// no approval was packaged).
func singleApproval(label, qrData, json string) []approvalTx {
	if qrData == "" {
		return nil
	}
	return []approvalTx{{label: label, qrData: qrData, json: json}}
}

// -------------------- CLIPBOARD --------------------

func copyToClipboard(text string) tea.Cmd {
	return func() tea.Msg {
		if clipboard.WriteAll(text) == nil {
			return clipboardCopiedMsg{}
		}
		return nil
	}
}

func copyPoolIDToClipboard(poolID string) tea.Cmd {
	return func() tea.Msg {
		if clipboard.WriteAll(poolID) == nil {
			return poolIDCopiedMsg{}
		}
		return nil
	}
}

func copyTxJsonToClipboard(text string) tea.Cmd {
	return func() tea.Msg {
		if clipboard.WriteAll(text) == nil {
			return txJsonCopiedMsg{}
		}
		return nil
	}
}

func clearClipboardMsg() tea.Cmd {
	return tea.Tick(2*time.Second, func(time.Time) tea.Msg {
		return struct{ clearClipboard bool }{true}
	})
}

// -------------------- ENS --------------------

func lookupENS(client *rpc.Client, address string) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return ensLookupResultMsg{address: address, err: fmt.Errorf("no RPC client")}
		}
		result := helpers.LookupENS(address, client.URL)
		return ensLookupResultMsg{address: address, ensName: result.Name, err: result.Error, debugInfo: result.DebugInfo}
	}
}

func resolveENS(client *rpc.Client, ensName string) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return ensForwardResolveMsg{ensName: ensName, err: fmt.Errorf("no RPC client")}
		}
		result := helpers.ResolveENS(ensName, client.URL)
		return ensForwardResolveMsg{ensName: ensName, address: result.Name, err: result.Error, debugInfo: result.DebugInfo}
	}
}

// -------------------- TERRA NULLIUS --------------------

func fetchTerraNumberOfClaims(client *rpc.Client) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return terraNullClaimsCountMsg{nil, fmt.Errorf("no RPC client")}
		}
		count, err := helpers.GetTerraNumberOfClaims(client.Client)
		return terraNullClaimsCountMsg{count, err}
	}
}

// -------------------- POOL PARTY --------------------

// poolPartySlippageBps is the 0.5% tolerance applied to minShares/minAssets.
const poolPartySlippageBps = 50

func poolPartyMinOut(v *big.Int) *big.Int {
	out := new(big.Int).Mul(v, big.NewInt(10000-poolPartySlippageBps))
	return out.Quo(out, big.NewInt(10000))
}

func loadPoolPartyState(client *rpc.Client, owner string, sessionVault common.Address) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return poolPartyStateMsg{owner: owner, err: fmt.Errorf("no RPC client")}
		}
		st, err := helpers.LoadPoolPartyState(client.Client, common.HexToAddress(owner), sessionVault)
		return poolPartyStateMsg{owner: owner, state: st, err: err}
	}
}

// packagePoolPartyDepositTx packages depositETH(from, minShares) with value=amountWei.
func packagePoolPartyDepositTx(client *rpc.Client, vault common.Address, fromAddr string, amountWei *big.Int, rpcURL string) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return packageTransactionMsg{err: fmt.Errorf("no RPC client")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		shares, err := helpers.PoolPartyPreviewDeposit(ctx, client.Client, vault, amountWei)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		minShares := poolPartyMinOut(shares)
		from := common.HexToAddress(fromAddr)
		calldata := helpers.BuildPoolPartyDepositETHCalldata(from, minShares)
		urStr, txJSON, err := rpc.PackUnsignedTxEIP4527(from, vault, amountWei, 0, calldata, rpcURL)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		summary := fmt.Sprintf("Pool Party deposit: %s ETH → ~%s AP (min %s)\nVault: %s",
			formatWeiExact(amountWei), formatWeiExact(shares), formatWeiExact(minShares), vault.Hex())
		return packageTransactionMsg{txDisplay: summary, txJSON: txJSON, qrData: urStr, format: "EIP-4527"}
	}
}

// packagePoolPartyRedeemTx packages redeemETH(shares, from, minAssets).
func packagePoolPartyRedeemTx(client *rpc.Client, vault common.Address, fromAddr string, shares *big.Int, rpcURL string) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return packageTransactionMsg{err: fmt.Errorf("no RPC client")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		assets, err := helpers.PoolPartyPreviewRedeem(ctx, client.Client, vault, shares)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		minAssets := poolPartyMinOut(assets)
		from := common.HexToAddress(fromAddr)
		calldata := helpers.BuildPoolPartyRedeemETHCalldata(shares, from, minAssets)
		urStr, txJSON, err := rpc.PackUnsignedTxEIP4527(from, vault, big.NewInt(0), 0, calldata, rpcURL)
		if err != nil {
			return packageTransactionMsg{err: err}
		}
		summary := fmt.Sprintf("Pool Party withdraw: %s AP → ~%s ETH (min %s)\nVault: %s",
			formatWeiExact(shares), formatWeiExact(assets), formatWeiExact(minAssets), vault.Hex())
		return packageTransactionMsg{txDisplay: summary, txJSON: txJSON, qrData: urStr, format: "EIP-4527"}
	}
}

func fetchTerraClaim(client *rpc.Client, index *big.Int) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return terraNullClaimQueryMsg{nil, fmt.Errorf("no RPC client")}
		}
		result, err := helpers.GetTerraClaim(client.Client, index)
		return terraNullClaimQueryMsg{result, err}
	}
}

// -------------------- UNISWAP / POOL --------------------

func fetchLiquidityPositions(rpcURL string, ownerAddr common.Address, cacheKey string, cache config.V4PositionCache) tea.Cmd {
	return func() tea.Msg {
		positions, nftCount, cache, diags, err := helpers.GetLiquidityPositions(rpcURL, ownerAddr, cache)
		return liquidityPositionsMsg{positions: positions, nftCount: nftCount, diagnostics: diags, cacheKey: cacheKey, cache: cache, err: err}
	}
}

func fetchPoolInfo(rpcURL, poolIDHex string) tea.Cmd {
	return func() tea.Msg {
		info, err := helpers.FetchPoolInfo(rpcURL, common.HexToHash(poolIDHex))
		return poolInfoResultMsg{poolID: poolIDHex, info: info, err: err}
	}
}

func fetchPoolDetailsCmd(rpcURL, poolIDHex string, tickSpacing int32) tea.Cmd {
	return func() tea.Msg {
		data, err := helpers.FetchPoolDetails(rpcURL, common.HexToHash(poolIDHex), tickSpacing)
		return poolDetailsMsg{poolID: poolIDHex, data: data, err: err}
	}
}

func fetchPoolKey(rpcURL, poolIDHex string) tea.Cmd {
	return func() tea.Msg {
		key, err := helpers.FetchPoolKey(rpcURL, common.HexToHash(poolIDHex))
		return poolKeyResultMsg{poolID: poolIDHex, key: key, err: err}
	}
}

// -------------------- BROWSER --------------------

// openInBrowser opens url in the system default browser.
// Tries xdg-open (Linux), open (macOS), then x-www-browser as fallback.
func openInBrowser(url string) tea.Cmd {
	return func() tea.Msg {
		for _, cmd := range []string{"xdg-open", "open", "x-www-browser"} {
			if path, err := exec.LookPath(cmd); err == nil {
				_ = exec.Command(path, url).Start()
				return nil
			}
		}
		return nil
	}
}

// -------------------- OSC 8 HYPERLINK PARSING --------------------

// logLinkRegion describes the visual column range of a single OSC 8 hyperlink in a log line.
type logLinkRegion struct {
	startCol int
	endCol   int
	url      string
}

// parseOSC8Links returns the visual column range of every OSC 8 hyperlink in line.
// Column positions use ansi.StringWidth so ANSI SGR codes are treated as zero-width.
func parseOSC8Links(line string) []logLinkRegion {
	const osc8Prefix = "\x1b]8;;"
	var regions []logLinkRegion
	visualCol := 0
	remaining := line

	for {
		idx := strings.Index(remaining, osc8Prefix)
		if idx < 0 {
			break
		}
		visualCol += ansi.StringWidth(remaining[:idx])
		after := remaining[idx+len(osc8Prefix):]

		belIdx := strings.IndexByte(after, '\x07')
		if belIdx < 0 {
			break
		}
		url := after[:belIdx]
		afterBEL := after[belIdx+1:]

		if url == "" {
			remaining = afterBEL
			continue
		}

		resetIdx := strings.Index(afterBEL, osc8Prefix)
		if resetIdx < 0 {
			break
		}
		displayWidth := ansi.StringWidth(afterBEL[:resetIdx])
		regions = append(regions, logLinkRegion{startCol: visualCol, endCol: visualCol + displayWidth, url: url})
		visualCol += displayWidth

		afterDisplay := afterBEL[resetIdx+len(osc8Prefix):]
		resetBEL := strings.IndexByte(afterDisplay, '\x07')
		if resetBEL < 0 {
			break
		}
		remaining = afterDisplay[resetBEL+1:]
	}
	return regions
}

// urlAtCol returns the URL of the OSC 8 hyperlink at visual column col, or "".
func urlAtCol(line string, col int) string {
	for _, r := range parseOSC8Links(line) {
		if col >= r.startCol && col < r.endCol {
			return r.url
		}
	}
	return ""
}
