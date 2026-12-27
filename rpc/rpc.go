package rpc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/rlp"
	qrterminal "github.com/mdp/qrterminal/v3"
)

// Client wraps an Ethereum RPC client
type Client struct {
	*ethclient.Client
	URL string
	// DetectedChainID is captured once at connect time (nil if the lookup
	// failed). Named distinctly from the embedded ChainID(ctx) method so that
	// method remains callable on Client.
	DetectedChainID *big.Int
	// Network is likewise detected once at connect time.
	Network Network
}

// ConnectResult holds the result of an RPC connection attempt
type ConnectResult struct {
	Client *Client
	Error  error
}

// Connect attempts to connect to an Ethereum RPC endpoint
func Connect(url string) ConnectResult {
	return ConnectWithTimeout(url, 8*time.Second)
}

// ConnectWithTimeout attempts to connect with a custom timeout
func ConnectWithTimeout(url string, timeout time.Duration) ConnectResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	client, err := ethclient.DialContext(ctx, url)
	if err != nil {
		return ConnectResult{Client: nil, Error: err}
	}

	// Best-effort: a failed chain ID lookup leaves ChainID nil, which downstream
	// callers treat as "assume mainnet" (see helpers.UniswapAddressesForChain).
	chainID, _ := client.ChainID(ctx)

	return ConnectResult{
		Client: &Client{
			Client:          client,
			URL:             url,
			DetectedChainID: chainID,
			Network:         DetectNetwork(ctx, client, chainID, url),
		},
		Error: nil,
	}
}

// TokenBalance represents an ERC20 token balance
type TokenBalance struct {
	Symbol   string
	Decimals uint8
	Balance  *big.Int
	Address  common.Address
}

// WatchedToken represents a token to query
type WatchedToken struct {
	Symbol      string
	Name        string
	Decimals    uint8
	Address     common.Address
	TotalSupply *big.Int // not currently displayed; stored for future use
	// ChainID is the network Address belongs to. Nil means mainnet.
	ChainID *big.Int
}

// WalletDetails contains all balance information for a wallet
type WalletDetails struct {
	Address    string
	EthWei     *big.Int
	Tokens     []TokenBalance
	LoadedAt   time.Time
	ErrMessage string
}

// LoadWalletDetails fetches ETH and token balances for an address
func LoadWalletDetails(client *Client, addr common.Address, watch []WatchedToken) WalletDetails {
	return LoadWalletDetailsWithTimeout(client, addr, watch, 12*time.Second)
}

// LoadWalletDetailsWithTimeout fetches wallet details with a custom timeout
func LoadWalletDetailsWithTimeout(client *Client, addr common.Address, watch []WatchedToken, timeout time.Duration) WalletDetails {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	d := WalletDetails{
		Address:  addr.Hex(),
		EthWei:   big.NewInt(0),
		LoadedAt: time.Now(),
	}

	if client == nil || client.Client == nil {
		d.ErrMessage = "No RPC client connected. Configure an RPC endpoint in Settings."
		return d
	}

	// ETH balance
	wei, err := client.BalanceAt(ctx, addr, nil)
	if err != nil {
		d.ErrMessage = "Failed to load ETH balance: " + err.Error()
		return d
	}
	d.EthWei = wei

	// ERC20 balances (simple sequential calls)
	// For speed later: replace with Multicall3 batching.
	var toks []TokenBalance
	for _, t := range watch {
		bal, err := erc20BalanceOf(ctx, client.Client, t.Address, addr)
		if err != nil {
			// skip token silently; you can surface in UI if desired
			continue
		}
		if bal.Sign() > 0 {
			toks = append(toks, TokenBalance{
				Symbol:   t.Symbol,
				Decimals: t.Decimals,
				Balance:  bal,
				Address:  t.Address,
			})
		}
	}

	sort.Slice(toks, func(i, j int) bool {
		return strings.ToLower(toks[i].Symbol) < strings.ToLower(toks[j].Symbol)
	})
	d.Tokens = toks

	return d
}

// GetBlockHeight retrieves the latest block number from the RPC endpoint
func GetBlockHeight(client *Client) (uint64, error) {
	return GetBlockHeightWithTimeout(client, 5*time.Second)
}

// GetBlockHeightWithTimeout retrieves the latest block number with a custom timeout
func GetBlockHeightWithTimeout(client *Client, timeout time.Duration) (uint64, error) {
	if client == nil || client.Client == nil {
		return 0, context.DeadlineExceeded
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	blockNumber, err := client.BlockNumber(ctx)
	if err != nil {
		return 0, err
	}

	return blockNumber, nil
}

// Minimal ERC20 balanceOf/allowance via eth_call.
var (
	// balanceOf(address) methodID = keccak256("balanceOf(address)")[:4]
	balanceOfSelector = []byte{0x70, 0xa0, 0x82, 0x31}
	// allowance(address,address) methodID = keccak256("allowance(address,address)")[:4]
	allowanceSelector = []byte{0xdd, 0x62, 0xed, 0x3e}
)

func erc20BalanceOf(ctx context.Context, client *ethclient.Client, token common.Address, owner common.Address) (*big.Int, error) {
	// calldata = selector + 32-byte left-padded address
	padded := common.LeftPadBytes(owner.Bytes(), 32)
	data := append(balanceOfSelector, padded...)

	// go-ethereum CallContract wants a CallMsg
	msg := ethereum.CallMsg{
		To:   &token,
		Data: data,
	}
	out, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return big.NewInt(0), nil
	}
	return new(big.Int).SetBytes(out), nil
}

// ERC20Allowance returns the amount of token that spender is allowed to transfer
// on behalf of owner, via eth_call (no gas cost).
func ERC20Allowance(ctx context.Context, client *Client, token, owner, spender common.Address) (*big.Int, error) {
	data := append(allowanceSelector,
		common.LeftPadBytes(owner.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(spender.Bytes(), 32)...)
	msg := ethereum.CallMsg{To: &token, Data: data}
	out, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return big.NewInt(0), nil
	}
	return new(big.Int).SetBytes(out), nil
}

// Permit2Address is the canonical Permit2 deployment, reused across every
// chain it's deployed to via a deterministic CREATE2 factory. [VERIFY]: not
// yet cross-checked against Etherscan from this environment (see the
// V4 tx-packaging notes in commands.go) — confirm before trusting with real
// funds.
var Permit2Address = common.HexToAddress("0x000000000022D473030F116dDEE9F6B43aC78BA3")

const permit2AllowanceABI = `[{"inputs":[{"name":"user","type":"address"},{"name":"token","type":"address"},{"name":"spender","type":"address"}],"name":"allowance","outputs":[{"name":"amount","type":"uint160"},{"name":"expiration","type":"uint48"},{"name":"nonce","type":"uint48"}],"stateMutability":"view","type":"function"}]`

// Permit2Allowance reads Permit2's allowance(owner, token, spender), mirroring
// ERC20Allowance's shape for the Universal Router's Permit2-based approval flow.
func Permit2Allowance(ctx context.Context, client *Client, token, owner, spender common.Address) (amount *big.Int, expiration, nonce uint64, err error) {
	parsed, err := abi.JSON(strings.NewReader(permit2AllowanceABI))
	if err != nil {
		return nil, 0, 0, err
	}
	data, err := parsed.Pack("allowance", owner, token, spender)
	if err != nil {
		return nil, 0, 0, err
	}
	out, err := client.CallContract(ctx, ethereum.CallMsg{To: &Permit2Address, Data: data}, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	vals, err := parsed.Unpack("allowance", out)
	if err != nil || len(vals) < 3 {
		return nil, 0, 0, fmt.Errorf("unpack Permit2 allowance: %w", err)
	}
	amount, _ = vals[0].(*big.Int)
	expBig, _ := vals[1].(*big.Int)
	nonceBig, _ := vals[2].(*big.Int)
	if amount == nil {
		amount = big.NewInt(0)
	}
	if expBig != nil {
		expiration = expBig.Uint64()
	}
	if nonceBig != nil {
		nonce = nonceBig.Uint64()
	}
	return amount, expiration, nonce, nil
}

// erc20SymbolABI describes the standard ERC-20 symbol() view function, used to
// decode the dynamic-string return value via abi.Unpack.
const erc20SymbolABI = `[{"inputs":[],"name":"symbol","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"}]`

// erc20NameABI describes the standard ERC-20 name() view function.
const erc20NameABI = `[{"inputs":[],"name":"name","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"}]`

// decimalsSelector methodID = keccak256("decimals()")[:4]
var decimalsSelector = []byte{0x31, 0x3c, 0xe5, 0x67}

// totalSupplySelector methodID = keccak256("totalSupply()")[:4]
var totalSupplySelector = []byte{0x18, 0x16, 0x0d, 0xdd}

// decodeABIStringOrBytes32 decodes an eth_call response as a dynamic ABI
// string via parsed.Unpack(method, raw); if that fails, it falls back to
// treating raw as a fixed bytes32 (a few legacy tokens, e.g. MKR, use that
// format for both symbol() and name() instead of a dynamic string).
func decodeABIStringOrBytes32(parsed abi.ABI, method string, raw []byte) string {
	if vals, err := parsed.Unpack(method, raw); err == nil && len(vals) > 0 {
		if s, ok := vals[0].(string); ok {
			return s
		}
	}
	if len(raw) == 32 {
		return strings.TrimRight(string(raw), "\x00")
	}
	return ""
}

// FetchERC20Metadata looks up a token contract's name(), symbol(),
// decimals() and totalSupply() via eth_call. name() and totalSupply() are
// purely cosmetic/informational (not used in balance math or quoting), so
// failures there are non-fatal — they come back empty/nil rather than
// failing the whole lookup. symbol() and decimals() are required for balance
// math and quoting, so those failures do return an error.
func FetchERC20Metadata(ctx context.Context, client *ethclient.Client, addr common.Address) (symbol, name string, decimals uint8, totalSupply *big.Int, err error) {
	if client == nil {
		return "", "", 0, nil, fmt.Errorf("no RPC client")
	}

	symParsed, err := abi.JSON(strings.NewReader(erc20SymbolABI))
	if err != nil {
		return "", "", 0, nil, err
	}
	symData, err := symParsed.Pack("symbol")
	if err != nil {
		return "", "", 0, nil, err
	}
	symRaw, err := client.CallContract(ctx, ethereum.CallMsg{To: &addr, Data: symData}, nil)
	if err != nil {
		return "", "", 0, nil, fmt.Errorf("symbol() call failed: %w", err)
	}
	symbol = decodeABIStringOrBytes32(symParsed, "symbol", symRaw)
	if symbol == "" {
		return "", "", 0, nil, fmt.Errorf("could not decode symbol() response — is this an ERC-20 contract?")
	}

	if nameParsed, perr := abi.JSON(strings.NewReader(erc20NameABI)); perr == nil {
		if nameData, perr := nameParsed.Pack("name"); perr == nil {
			if nameRaw, cerr := client.CallContract(ctx, ethereum.CallMsg{To: &addr, Data: nameData}, nil); cerr == nil {
				name = decodeABIStringOrBytes32(nameParsed, "name", nameRaw)
			}
		}
	}

	decRaw, err := client.CallContract(ctx, ethereum.CallMsg{To: &addr, Data: decimalsSelector}, nil)
	if err != nil {
		return "", "", 0, nil, fmt.Errorf("decimals() call failed: %w", err)
	}
	if len(decRaw) < 32 {
		return "", "", 0, nil, fmt.Errorf("unexpected decimals() response")
	}
	decimals = decRaw[31]

	if supplyRaw, serr := client.CallContract(ctx, ethereum.CallMsg{To: &addr, Data: totalSupplySelector}, nil); serr == nil && len(supplyRaw) >= 32 {
		totalSupply = new(big.Int).SetBytes(supplyRaw)
	}

	return symbol, name, decimals, totalSupply, nil
}


// bytewordsLookup maps each byte value (0-255) to its 2-character minimal bytewords encoding.
// Source: Blockchain Commons bc-bytewords specification (https://github.com/BlockchainCommons/bc-bytewords).
// Each pair at [i*2, i*2+1] is the first and last character of the word for byte value i.
var bytewordsLookup = [512]byte{
	'a', 'e', 'a', 'd', 'a', 'o', 'a', 'x', 'a', 'a', 'a', 'h', 'a', 'm', 'a', 't', // 0-7:   able acid also apex aqua arch atom aunt
	'a', 'y', 'a', 's', 'b', 'k', 'b', 'd', 'b', 'n', 'b', 't', 'b', 'a', 'b', 's', // 8-15:  away axis back bald barn belt beta bias
	'b', 'e', 'b', 'y', 'b', 'g', 'b', 'w', 'b', 'b', 'b', 'z', 'c', 'm', 'c', 'h', // 16-23: blue body brag brew bulb buzz calm cash
	'c', 's', 'c', 'f', 'c', 'y', 'c', 'w', 'c', 'e', 'c', 'a', 'c', 'k', 'c', 't', // 24-31: cats chef city claw code cola cook cost
	'c', 'x', 'c', 'l', 'c', 'p', 'c', 'n', 'd', 'k', 'd', 'a', 'd', 's', 'd', 'i', // 32-39: crux curl cusp cyan dark data days deli
	'd', 'e', 'd', 't', 'd', 'r', 'd', 'n', 'd', 'w', 'd', 'p', 'd', 'm', 'd', 'l', // 40-47: dice diet door down draw drop drum dull
	'd', 'y', 'e', 'h', 'e', 'y', 'e', 'o', 'e', 'e', 'e', 'c', 'e', 'n', 'e', 'm', // 48-55: duty each easy echo edge epic even exam
	'e', 't', 'e', 's', 'f', 't', 'f', 'r', 'f', 'n', 'f', 's', 'f', 'm', 'f', 'h', // 56-63: exit eyes fact fair fern figs film fish
	'f', 'z', 'f', 'p', 'f', 'w', 'f', 'x', 'f', 'y', 'f', 'e', 'f', 'g', 'f', 'l', // 64-71: fizz flap flew flux foxy free frog fuel
	'f', 'd', 'g', 'a', 'g', 'e', 'g', 'r', 'g', 's', 'g', 't', 'g', 'l', 'g', 'w', // 72-79: fund gala game gear gems gift girl glow
	'g', 'd', 'g', 'y', 'g', 'm', 'g', 'u', 'g', 'h', 'g', 'o', 'h', 'f', 'h', 'g', // 80-87: good gray grim guru gush gyro half hang
	'h', 'd', 'h', 'k', 'h', 't', 'h', 'p', 'h', 'h', 'h', 'l', 'h', 'y', 'h', 'e', // 88-95: hard hawk heat help high hill holy hope
	'h', 'n', 'h', 's', 'i', 'd', 'i', 'a', 'i', 'e', 'i', 'h', 'i', 'y', 'i', 'o', // 96-103: horn huts iced idea idle inch inky into
	'i', 's', 'i', 'n', 'i', 'm', 'j', 'e', 'j', 'z', 'j', 'n', 'j', 't', 'j', 'l', // 104-111: iris iron item jade jazz join jolt jowl
	'j', 'o', 'j', 's', 'j', 'p', 'j', 'k', 'j', 'y', 'k', 'p', 'k', 'o', 'k', 't', // 112-119: judo jugs jump junk jury keep keno kept
	'k', 's', 'k', 'k', 'k', 'n', 'k', 'g', 'k', 'e', 'k', 'i', 'k', 'b', 'l', 'b', // 120-127: keys kick kiln king kite kiwi knob lamb
	'l', 'a', 'l', 'y', 'l', 'f', 'l', 's', 'l', 'r', 'l', 'p', 'l', 'n', 'l', 't', // 128-135: lava lazy leaf legs liar limp lion list
	'l', 'o', 'l', 'd', 'l', 'e', 'l', 'u', 'l', 'k', 'l', 'g', 'm', 'n', 'm', 'y', // 136-143: logo loud love luau luck lung main many
	'm', 'h', 'm', 'e', 'm', 'o', 'm', 'u', 'm', 'w', 'm', 'd', 'm', 't', 'm', 's', // 144-151: math maze memo menu meow mild mint miss
	'm', 'k', 'n', 'l', 'n', 'y', 'n', 'd', 'n', 's', 'n', 't', 'n', 'n', 'n', 'e', // 152-159: monk nail navy need news next noon note
	'n', 'b', 'o', 'y', 'o', 'e', 'o', 't', 'o', 'x', 'o', 'n', 'o', 'l', 'o', 's', // 160-167: numb obey oboe omit onyx open oval owls
	'p', 'd', 'p', 't', 'p', 'k', 'p', 'y', 'p', 's', 'p', 'm', 'p', 'l', 'p', 'e', // 168-175: paid part peck play plus poem pool pose
	'p', 'f', 'p', 'a', 'p', 'r', 'q', 'd', 'q', 'z', 'r', 'e', 'r', 'p', 'r', 'l', // 176-183: puff puma purr quad quiz race ramp real
	'r', 'o', 'r', 'h', 'r', 'd', 'r', 'k', 'r', 'f', 'r', 'y', 'r', 'n', 'r', 's', // 184-191: redo rich road rock roof ruby ruin runs
	'r', 't', 's', 'e', 's', 'a', 's', 'r', 's', 's', 's', 'k', 's', 'w', 's', 't', // 192-199: rust safe saga scar sets silk skew slot
	's', 'p', 's', 'o', 's', 'g', 's', 'b', 's', 'f', 's', 'n', 't', 'o', 't', 'k', // 200-207: soap solo song stub surf swan taco task
	't', 'i', 't', 't', 't', 'd', 't', 'e', 't', 'y', 't', 'l', 't', 'b', 't', 's', // 208-215: taxi tent tied time tiny toil tomb toys
	't', 'p', 't', 'a', 't', 'n', 'u', 'y', 'u', 'o', 'u', 't', 'u', 'e', 'u', 'r', // 216-223: trip tuna twin ugly undo unit urge user
	'v', 't', 'v', 'y', 'v', 'o', 'v', 'l', 'v', 'e', 'v', 'w', 'v', 'a', 'v', 'd', // 224-231: vast very veto vial vibe view visa void
	'v', 's', 'w', 'l', 'w', 'd', 'w', 'm', 'w', 'p', 'w', 'e', 'w', 'y', 'w', 's', // 232-239: vows wall wand warm wasp wave waxy webs
	'w', 't', 'w', 'n', 'w', 'z', 'w', 'f', 'w', 'k', 'y', 'k', 'y', 'n', 'y', 'l', // 240-247: what when whiz wolf work yank yawn yell
	'y', 'a', 'y', 't', 'z', 's', 'z', 'o', 'z', 't', 'z', 'c', 'z', 'e', 'z', 'm', // 248-255: yoga yurt zaps zero zest zinc zone zoom
}

// encodeBytewordsMinimal encodes bytes using the UR bytewords minimal encoding
// (first + last character of each word, concatenated).
func encodeBytewordsMinimal(data []byte) string {
	result := make([]byte, len(data)*2)
	for i, b := range data {
		result[i*2] = bytewordsLookup[int(b)*2]
		result[i*2+1] = bytewordsLookup[int(b)*2+1]
	}
	return string(result)
}

// cborLengthHeader returns CBOR major-type + length header bytes.
func cborLengthHeader(majorType byte, length int) []byte {
	mt := majorType << 5
	switch {
	case length <= 23:
		return []byte{mt | byte(length)}
	case length <= 0xFF:
		return []byte{mt | 24, byte(length)}
	case length <= 0xFFFF:
		return []byte{mt | 25, byte(length >> 8), byte(length)}
	default:
		return []byte{mt | 26, byte(length >> 24), byte(length >> 16), byte(length >> 8), byte(length)}
	}
}

// cborBytesField encodes a byte slice as a CBOR byte string (major type 2).
func cborBytesField(data []byte) []byte {
	h := cborLengthHeader(2, len(data))
	return append(h, data...)
}

// cborUintField encodes a uint64 as a CBOR unsigned integer (major type 0).
func cborUintField(v uint64) []byte {
	switch {
	case v <= 23:
		return []byte{byte(v)}
	case v <= 0xFF:
		return []byte{0x18, byte(v)}
	case v <= 0xFFFF:
		return []byte{0x19, byte(v >> 8), byte(v)}
	default:
		return []byte{0x1A, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
	}
}

// rlpEIP1559UnsignedTx is the RLP structure for an EIP-1559 type-2 signing preimage.
// Per EIP-1559/EIP-2718: 0x02 || rlp([chainId, nonce, maxPriorityFeePerGas, maxFeePerGas, gasLimit, to, value, data, accessList])
type rlpEIP1559UnsignedTx struct {
	ChainID              *big.Int
	Nonce                uint64
	MaxPriorityFeePerGas *big.Int
	MaxFeePerGas         *big.Int
	Gas                  uint64
	To                   common.Address
	Value                *big.Int
	Data                 []byte
	AccessList           []struct{}
}

// buildEthSignRequestCBOR builds the CBOR payload for an EIP-4527 eth-sign-request.
// Map structure:
//
//	1: tag(37, bytes(16)) — request-id UUID
//	2: bytes             — RLP-encoded unsigned transaction
//	3: uint(1)           — data-type = transaction
//	4: uint              — chain-id
//	6: bytes(20)         — from address
func buildEthSignRequestCBOR(requestID [16]byte, signData []byte, chainID uint64, fromAddr common.Address) []byte {
	var buf []byte
	buf = append(buf, 0xA5) // map(5)

	buf = append(buf, 0x01)       // key 1
	buf = append(buf, 0xD8, 0x25) // tag(37) — UUID type
	buf = append(buf, 0x50)       // bytes(16)
	buf = append(buf, requestID[:]...)

	buf = append(buf, 0x02) // key 2
	buf = append(buf, cborBytesField(signData)...)

	buf = append(buf, 0x03) // key 3
	buf = append(buf, 0x01) // uint(1) — transaction type

	buf = append(buf, 0x04) // key 4
	buf = append(buf, cborUintField(chainID)...)

	buf = append(buf, 0x06) // key 6
	buf = append(buf, cborBytesField(fromAddr.Bytes())...)

	return buf
}

// BuildUnsignedTxEIP4527 assembles an EIP-4527 UR from already-known transaction
// parameters. Unlike PackUnsignedTxEIP4527 it does not require an RPC connection,
// making it suitable for offline testing and batch tooling.
func BuildUnsignedTxEIP4527(from, to common.Address, value *big.Int, gasLimit uint64, data []byte, nonce uint64, maxPriorityFeePerGas, maxFeePerGas, chainID *big.Int) (urString string, txJSON string, err error) {
	rlpBytes, err := rlp.EncodeToBytes(&rlpEIP1559UnsignedTx{
		ChainID:              chainID,
		Nonce:                nonce,
		MaxPriorityFeePerGas: maxPriorityFeePerGas,
		MaxFeePerGas:         maxFeePerGas,
		Gas:                  gasLimit,
		To:                   to,
		Value:                value,
		Data:                 data,
		AccessList:           []struct{}{},
	})
	if err != nil {
		return "", "", err
	}
	signData := append([]byte{0x02}, rlpBytes...)

	var requestID [16]byte
	if _, err := rand.Read(requestID[:]); err != nil {
		return "", "", err
	}
	requestID[6] = (requestID[6] & 0x0F) | 0x40
	requestID[8] = (requestID[8] & 0x3F) | 0x80

	cborData := buildEthSignRequestCBOR(requestID, signData, chainID.Uint64(), from)
	checksum := crc32.ChecksumIEEE(cborData)
	payload := append(cborData, byte(checksum>>24), byte(checksum>>16), byte(checksum>>8), byte(checksum))
	urStr := "ur:eth-sign-request/" + encodeBytewordsMinimal(payload)

	txFields := map[string]interface{}{
		"from":                 from.Hex(),
		"to":                   to.Hex(),
		"value":                fmt.Sprintf("0x%x", value),
		"nonce":                fmt.Sprintf("0x%x", nonce),
		"maxPriorityFeePerGas": fmt.Sprintf("0x%x", maxPriorityFeePerGas),
		"maxFeePerGas":         fmt.Sprintf("0x%x", maxFeePerGas),
		"gasLimit":             fmt.Sprintf("0x%x", gasLimit),
		"chainId":              fmt.Sprintf("0x%x", chainID),
		"type":                 "0x2",
		"requestId":            hex.EncodeToString(requestID[:]),
	}
	if len(data) > 0 {
		txFields["data"] = "0x" + hex.EncodeToString(data)
	}
	jsonBytes, jsonErr := json.MarshalIndent(txFields, "", "  ")
	if jsonErr != nil {
		txJSON = "{}"
	} else {
		txJSON = string(jsonBytes)
	}
	return urStr, txJSON, nil
}

// TxParams holds the network-fetched parameters needed to build an EIP-1559 tx.
type TxParams struct {
	Nonce   uint64
	Tip     *big.Int
	MaxFee  *big.Int
	ChainID *big.Int
}

// FetchTxParams fetches the current pending nonce, suggested tip, effective max
// fee, and chain ID from rpcURL in a single connection. Callers can use the
// result with BuildUnsignedTxEIP4527 to package multiple transactions in
// sequence (e.g. approve at Nonce, swap at Nonce+1).
func FetchTxParams(rpcURL string, from common.Address) (TxParams, error) {
	client, err := ethclient.Dial(rpcURL)
	if err != nil {
		return TxParams{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	nonce, err := client.PendingNonceAt(ctx, from)
	if err != nil {
		return TxParams{}, err
	}
	tip, err := client.SuggestGasTipCap(ctx)
	if err != nil {
		return TxParams{}, err
	}
	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return TxParams{}, err
	}
	maxFee := new(big.Int).Add(new(big.Int).Mul(header.BaseFee, big.NewInt(2)), tip)
	chainID, err := client.ChainID(ctx)
	if err != nil {
		return TxParams{}, err
	}
	return TxParams{Nonce: nonce, Tip: tip, MaxFee: maxFee, ChainID: chainID}, nil
}

// EstimateGasWithBuffer calls eth_estimateGas and returns the result with a
// 25% safety buffer, rounded up to the nearest 1000. Pass this to
// PackUnsignedTxEIP4527 / BuildUnsignedTxEIP4527 when the gas cost of a
// contract call is not known in advance.
func EstimateGasWithBuffer(rpcURL string, from, to common.Address, value *big.Int, data []byte) (uint64, error) {
	client, err := ethclient.Dial(rpcURL)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	estimate, err := client.EstimateGas(ctx, ethereum.CallMsg{
		From:  from,
		To:    &to,
		Value: value,
		Data:  data,
	})
	if err != nil {
		return 0, err
	}
	buffered := (estimate*5/4 + 999) / 1000 * 1000
	return buffered, nil
}

// PackUnsignedTxEIP4527 fetches live nonce/fees/chainId from rpcURL then
// delegates to BuildUnsignedTxEIP4527. Pass gasLimit=0 to have the gas limit
// estimated live via eth_estimateGas (with a 25% buffer).
func PackUnsignedTxEIP4527(from common.Address, to common.Address, value *big.Int, gasLimit uint64, data []byte, rpcURL string) (urString string, txJSON string, err error) {
	p, err := FetchTxParams(rpcURL, from)
	if err != nil {
		return "", "", err
	}
	if gasLimit == 0 {
		gasLimit, err = EstimateGasWithBuffer(rpcURL, from, to, value, data)
		if err != nil {
			return "", "", fmt.Errorf("eth_estimateGas: %w", err)
		}
	}
	return BuildUnsignedTxEIP4527(from, to, value, gasLimit, data, p.Nonce, p.Tip, p.MaxFee, p.ChainID)
}

// MaxETHSend is a "send entire balance" ETH transfer: Value is the live
// balance minus Fee, where Fee = GasLimit × Params.MaxFee — exactly what a node
// reserves up front, so the packaged tx can never fail for insufficient funds.
// The unused part of Fee (MaxFee is 2×baseFee+tip) is refunded to the sender,
// so a small remainder stays in the account.
type MaxETHSend struct {
	Params   TxParams
	GasLimit uint64
	Value    *big.Int
	Fee      *big.Int
}

// ComputeMaxETHSend fetches live balance and fee params and computes the max
// sendable ETH. A recipient with no code gets the fixed 21000 transfer gas;
// a contract recipient gets a buffered eth_estimateGas.
func ComputeMaxETHSend(rpcURL string, from, to common.Address) (MaxETHSend, error) {
	p, err := FetchTxParams(rpcURL, from)
	if err != nil {
		return MaxETHSend{}, err
	}

	client, err := ethclient.Dial(rpcURL)
	if err != nil {
		return MaxETHSend{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	balance, err := client.BalanceAt(ctx, from, nil)
	if err != nil {
		return MaxETHSend{}, err
	}
	code, err := client.CodeAt(ctx, to, nil)
	if err != nil {
		return MaxETHSend{}, err
	}

	gasLimit := uint64(21000)
	if len(code) > 0 {
		gasLimit, err = EstimateGasWithBuffer(rpcURL, from, to, big.NewInt(1), nil)
		if err != nil {
			return MaxETHSend{}, fmt.Errorf("eth_estimateGas: %w", err)
		}
	}

	fee := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), p.MaxFee)
	value := new(big.Int).Sub(balance, fee)
	if value.Sign() <= 0 {
		return MaxETHSend{}, fmt.Errorf("balance too low to cover gas (need %s wei)", fee)
	}
	return MaxETHSend{Params: p, GasLimit: gasLimit, Value: value, Fee: fee}, nil
}

// TransactionPackageEIP4527 contains transaction data packaged per EIP-4527
type TransactionPackageEIP4527 struct {
	URData  string // UR-encoded CBOR/RLP payload for QR display
	Summary string // Human-readable transaction summary
}

// PackageTransactionEIP4527 creates an EIP-4527 compliant unsigned ETH transfer package.
// The transaction is RLP-encoded, CBOR-wrapped, and UR-encoded for air-gapped signing.
func PackageTransactionEIP4527(fromAddress common.Address, toAddress common.Address, amount *big.Int, rpcURL string) (TransactionPackageEIP4527, error) {
	urStr, _, err := PackUnsignedTxEIP4527(fromAddress, toAddress, amount, 0, nil, rpcURL)
	if err != nil {
		return TransactionPackageEIP4527{}, err
	}
	summary := "Transfer " + new(big.Float).Quo(
		new(big.Float).SetInt(amount),
		new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
	).Text('f', 6) + " ETH → " + toAddress.Hex()
	return TransactionPackageEIP4527{URData: urStr, Summary: summary}, nil
}

// weiToEthStr formats a wei amount as an ETH string (up to 6 decimal places).
func weiToEthStr(wei *big.Int) string {
	if wei == nil || wei.Sign() == 0 {
		return "0 ETH"
	}
	eth := new(big.Float).Quo(
		new(big.Float).SetInt(wei),
		new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
	)
	return eth.Text('f', 6) + " ETH"
}

// weiToGweiStr formats a wei amount as a Gwei string (up to 4 decimal places).
func weiToGweiStr(wei *big.Int) string {
	if wei == nil || wei.Sign() == 0 {
		return "0 Gwei"
	}
	gwei := new(big.Float).Quo(
		new(big.Float).SetInt(wei),
		new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(9), nil)),
	)
	return gwei.Text('f', 4) + " Gwei"
}

// decodeRawTx hex-decodes and RLP/binary-unmarshals a "0x..."-prefixed signed
// transaction payload.
func decodeRawTx(rawHex string) (*types.Transaction, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(rawHex), "0x")
	raw, err := hex.DecodeString(cleaned)
	if err != nil {
		return nil, fmt.Errorf("invalid hex: %w", err)
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return nil, fmt.Errorf("not a signed transaction: %w", err)
	}
	return tx, nil
}

// DecodedSignedTx holds human-readable fields extracted from a pasted signed
// transaction. The sender is recovered from the transaction's own signature —
// no private key is ever read or required.
type DecodedSignedTx struct {
	Hash       string
	From       string
	To         string
	ValueHuman string
	Nonce      uint64
	Gas        uint64
	// Exactly one of these is populated, matching the pasted tx's own type —
	// a legacy (type-0) tx uses GasPriceHuman, an EIP-1559 (type-2) tx uses
	// MaxFeeHuman/PriorityFeeHuman. This app only ever packages EIP-1559
	// transactions itself, but a pasted signed tx was constructed externally
	// and may legitimately be either type.
	IsEIP1559        bool
	GasPriceHuman    string
	MaxFeeHuman      string
	PriorityFeeHuman string
	ChainID          *big.Int
	Data             []byte
	JSON             string // pretty-printed transaction JSON
}

// DecodeSignedRawTx parses a "0x..." pre-signed raw transaction and extracts
// display fields for the paste-transaction preview.
func DecodeSignedRawTx(rawHex string) (DecodedSignedTx, error) {
	tx, err := decodeRawTx(rawHex)
	if err != nil {
		return DecodedSignedTx{}, err
	}

	from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	if err != nil {
		return DecodedSignedTx{}, fmt.Errorf("recover sender: %w", err)
	}

	to := ""
	if tx.To() != nil {
		to = tx.To().Hex()
	}

	prettyJSON := ""
	if rawJSON, err := tx.MarshalJSON(); err == nil {
		var buf bytes.Buffer
		if err := json.Indent(&buf, rawJSON, "", "  "); err == nil {
			prettyJSON = buf.String()
		}
	}

	decoded := DecodedSignedTx{
		Hash:       tx.Hash().Hex(),
		From:       from.Hex(),
		To:         to,
		ValueHuman: weiToEthStr(tx.Value()),
		Nonce:      tx.Nonce(),
		Gas:        tx.Gas(),
		ChainID:    tx.ChainId(),
		Data:       tx.Data(),
		JSON:       prettyJSON,
	}
	if tx.Type() == types.DynamicFeeTxType {
		decoded.IsEIP1559 = true
		decoded.MaxFeeHuman = weiToGweiStr(tx.GasFeeCap())
		decoded.PriorityFeeHuman = weiToGweiStr(tx.GasTipCap())
	} else {
		decoded.GasPriceHuman = weiToGweiStr(tx.GasPrice())
	}
	return decoded, nil
}

// SendRawTransaction decodes a "0x..." pre-signed raw transaction and relays
// it to the connected RPC endpoint via eth_sendRawTransaction. It only
// broadcasts a transaction the user has already signed externally and pasted
// in — the app never signs anything or holds private keys.
func SendRawTransaction(client *Client, rawHex string) (txHash string, err error) {
	if client == nil || client.Client == nil {
		return "", context.DeadlineExceeded
	}

	tx, err := decodeRawTx(rawHex)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	if err := client.SendTransaction(ctx, tx); err != nil {
		return "", err
	}
	return tx.Hash().Hex(), nil
}

// TxOnChainInfo holds human-readable on-chain data for a confirmed (mined) transaction.
type TxOnChainInfo struct {
	Hash              string
	Status            string // "Success" or "Failed"
	BlockNumber       uint64
	BlockHash         string
	From              string
	To                string
	ValueHuman        string
	Nonce             uint64
	GasUsed           uint64
	EffectiveGasPrice string
	TransactionIndex  uint
	Confirmations     uint64
	RevertReason      string // best-effort explanation when Status == "Failed"
	Logs              []*types.Log
}

// revertReason re-simulates a failed transaction via eth_call at its parent
// block to recover the revert reason the receipt itself doesn't carry.
// Best-effort: returns "" if the sender can't be recovered or the call
// doesn't yield a usable error.
func revertReason(ctx context.Context, client *Client, tx *types.Transaction, blockNumber *big.Int) string {
	from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	if err != nil {
		return ""
	}

	// tx.GasPrice() is never nil, even for an EIP-1559 tx — go-ethereum
	// returns GasFeeCap as a legacy-compat value for DynamicFeeTx. Setting
	// GasPrice alongside GasFeeCap/GasTipCap makes the eth_call request
	// carry both, which every node rejects with "both gasPrice and
	// (maxFeePerGas or maxPriorityFeePerGas) specified" — masking whatever
	// the transaction's real revert reason was. Only set the fields that
	// match the tx's actual type.
	msg := ethereum.CallMsg{
		From:  from,
		To:    tx.To(),
		Gas:   tx.Gas(),
		Value: tx.Value(),
		Data:  tx.Data(),
	}
	if tx.Type() == types.DynamicFeeTxType {
		msg.GasFeeCap = tx.GasFeeCap()
		msg.GasTipCap = tx.GasTipCap()
	} else {
		msg.GasPrice = tx.GasPrice()
	}

	_, callErr := client.CallContract(ctx, msg, new(big.Int).Sub(blockNumber, big.NewInt(1)))
	if callErr == nil {
		return ""
	}

	if dataErr, ok := callErr.(gethrpc.DataError); ok {
		if hexStr, ok := dataErr.ErrorData().(string); ok {
			if data, decErr := hexutil.Decode(hexStr); decErr == nil {
				if reason, rErr := abi.UnpackRevert(data); rErr == nil && reason != "" {
					return reason
				}
			}
		}
	}
	return callErr.Error()
}

// GetTransactionOnChain looks up a broadcast transaction by hash and returns
// its on-chain data once mined. (nil, false, nil) means the transaction
// hasn't been mined yet — the expected state while polling, not an error.
func GetTransactionOnChain(client *Client, txHash common.Hash) (*TxOnChainInfo, bool, error) {
	if client == nil || client.Client == nil {
		return nil, false, context.DeadlineExceeded
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	receipt, err := client.TransactionReceipt(ctx, txHash)
	if err != nil {
		if errors.Is(err, ethereum.NotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}

	tx, _, err := client.TransactionByHash(ctx, txHash)
	if err != nil {
		return nil, false, err
	}

	status := "Failed"
	if receipt.Status == types.ReceiptStatusSuccessful {
		status = "Success"
	}

	to := ""
	if tx.To() != nil {
		to = tx.To().Hex()
	}
	fromStr := ""
	if from, sErr := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx); sErr == nil {
		fromStr = from.Hex()
	}

	var confirmations uint64
	if head, hErr := GetBlockHeight(client); hErr == nil && head >= receipt.BlockNumber.Uint64() {
		confirmations = head - receipt.BlockNumber.Uint64() + 1
	}

	reason := ""
	if status == "Failed" {
		reason = revertReason(ctx, client, tx, receipt.BlockNumber)
	}

	return &TxOnChainInfo{
		Hash:              receipt.TxHash.Hex(),
		Status:            status,
		BlockNumber:       receipt.BlockNumber.Uint64(),
		BlockHash:         receipt.BlockHash.Hex(),
		From:              fromStr,
		To:                to,
		ValueHuman:        weiToEthStr(tx.Value()),
		Nonce:             tx.Nonce(),
		GasUsed:           receipt.GasUsed,
		EffectiveGasPrice: weiToGweiStr(receipt.EffectiveGasPrice),
		TransactionIndex:  receipt.TransactionIndex,
		Confirmations:     confirmations,
		RevertReason:      reason,
		Logs:              receipt.Logs,
	}, true, nil
}

// GenerateQRCode converts a string into a QR code representation for terminal display.
// Returns the QR code as a string that can be rendered in the TUI.
func GenerateQRCode(data string) string {
	var buf bytes.Buffer
	config := qrterminal.Config{
		Level:     qrterminal.L,
		Writer:    &buf,
		BlackChar: qrterminal.BLACK,
		WhiteChar: qrterminal.WHITE,
		QuietZone: 1,
	}
	qrterminal.GenerateWithConfig(data, config)
	return buf.String()
}

// generateQRCodeCompact renders a QR code using half-block Unicode characters so
// each module occupies one terminal column (half the width of the full-block mode).
func generateQRCodeCompact(data string) string {
	var buf bytes.Buffer
	config := qrterminal.Config{
		HalfBlocks:     true,
		Level:          qrterminal.L,
		Writer:         &buf,
		BlackChar:      qrterminal.BLACK_BLACK,
		BlackWhiteChar: qrterminal.BLACK_WHITE,
		WhiteChar:      qrterminal.WHITE_WHITE,
		WhiteBlackChar: qrterminal.WHITE_BLACK,
		QuietZone:      1,
	}
	qrterminal.GenerateWithConfig(data, config)
	return buf.String()
}

// decodeBytewordsMinimal is the inverse of encodeBytewordsMinimal.
func decodeBytewordsMinimal(encoded string) ([]byte, error) {
	if len(encoded)%2 != 0 {
		return nil, fmt.Errorf("odd bytewords length %d", len(encoded))
	}
	type pair [2]byte
	rev := make(map[pair]byte, 256)
	for i := 0; i < 256; i++ {
		rev[pair{bytewordsLookup[i*2], bytewordsLookup[i*2+1]}] = byte(i)
	}
	out := make([]byte, len(encoded)/2)
	for i := 0; i < len(encoded); i += 2 {
		b, ok := rev[pair{encoded[i], encoded[i+1]}]
		if !ok {
			return nil, fmt.Errorf("invalid bytewords pair at %d: %q", i, encoded[i:i+2])
		}
		out[i/2] = b
	}
	return out, nil
}

// GenerateAnimatedQRFrames splits a single-part UR string into BCUR-style
// sequential multi-part frames and returns compact half-block QR ASCII art for
// each frame.  maxChunkBytes controls how many bytes of the original CBOR
// payload go into each part; smaller values produce more frames but each QR
// fits on screen without horizontal scrolling.
func GenerateAnimatedQRFrames(urString string, maxChunkBytes int) ([]string, error) {
	// Parse "ur:TYPE/BYTEWORDS"
	if !strings.HasPrefix(urString, "ur:") {
		return nil, fmt.Errorf("not a UR string")
	}
	rest := urString[3:]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return nil, fmt.Errorf("missing slash in UR")
	}
	urType := rest[:slash]
	bwStr := rest[slash+1:]

	// Decode bytewords → cborData + 4-byte CRC32 suffix
	payload, err := decodeBytewordsMinimal(bwStr)
	if err != nil {
		return nil, fmt.Errorf("bytewords decode: %w", err)
	}
	if len(payload) < 5 {
		return nil, fmt.Errorf("payload too short")
	}
	cborData := payload[:len(payload)-4]
	storedCRC := uint32(payload[len(payload)-4])<<24 |
		uint32(payload[len(payload)-3])<<16 |
		uint32(payload[len(payload)-2])<<8 |
		uint32(payload[len(payload)-1])
	if crc32.ChecksumIEEE(cborData) != storedCRC {
		return nil, fmt.Errorf("CRC32 mismatch in source UR")
	}

	msgLen := len(cborData)
	msgCRC := crc32.ChecksumIEEE(cborData)
	numChunks := (msgLen + maxChunkBytes - 1) / maxChunkBytes
	if numChunks < 1 {
		numChunks = 1
	}

	frames := make([]string, numChunks)
	for i := 0; i < numChunks; i++ {
		start := i * maxChunkBytes
		end := start + maxChunkBytes
		if end > msgLen {
			end = msgLen
		}
		chunk := cborData[start:end]

		// BCUR multi-part part: CBOR array(5)[seqNum, seqLen, msgLen, msgCRC, fragment]
		var part []byte
		part = append(part, 0x85) // array(5)
		part = append(part, cborUintField(uint64(i+1))...)
		part = append(part, cborUintField(uint64(numChunks))...)
		part = append(part, cborUintField(uint64(msgLen))...)
		part = append(part, cborUintField(uint64(msgCRC))...)
		part = append(part, cborBytesField(chunk)...)

		// Append CRC32 of this part (mirrors the single-part payload convention)
		pc := crc32.ChecksumIEEE(part)
		part = append(part, byte(pc>>24), byte(pc>>16), byte(pc>>8), byte(pc))

		frameUR := fmt.Sprintf("ur:%s/%d-%d/%s", urType, i+1, numChunks, encodeBytewordsMinimal(part))
		frames[i] = generateQRCodeCompact(frameUR)
	}
	return frames, nil
}

// -------------------- EIP-4527 inbound signature decoding --------------------
//
// The functions below are the read-side counterpart to the UR/bytewords/CBOR
// encoders above. They let the wallet recognize a real EIP-4527 offline
// signer's reply (ur:eth-signature, a CBOR map carrying only a 65-byte
// signature and the request-id it answers) and recombine it with the tx
// fields the wallet itself already packaged, to produce a broadcastable
// signed transaction. No private key ever touches this code path — only a
// signature the user's own external signer already produced.

// cborTag wraps a CBOR tagged value (major type 6), e.g. tag(37) for a UUID.
type cborTag struct {
	tag   uint64
	value interface{}
}

// decodeCBORItem decodes a single CBOR data item from the front of data,
// returning the decoded value and the remaining unconsumed bytes. It covers
// just enough of the spec (major types 0,2,3,4,5,6 with short/8/16/32-bit
// length encodings) to parse the small, flat maps EIP-4527 messages use —
// it is not a general-purpose CBOR decoder.
func decodeCBORItem(data []byte) (interface{}, []byte, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("unexpected end of CBOR data")
	}
	major := data[0] >> 5
	arg := data[0] & 0x1F
	rest := data[1:]

	readLength := func() (uint64, []byte, error) {
		switch {
		case arg <= 23:
			return uint64(arg), rest, nil
		case arg == 24:
			if len(rest) < 1 {
				return 0, nil, fmt.Errorf("truncated 1-byte length")
			}
			return uint64(rest[0]), rest[1:], nil
		case arg == 25:
			if len(rest) < 2 {
				return 0, nil, fmt.Errorf("truncated 2-byte length")
			}
			return uint64(rest[0])<<8 | uint64(rest[1]), rest[2:], nil
		case arg == 26:
			if len(rest) < 4 {
				return 0, nil, fmt.Errorf("truncated 4-byte length")
			}
			return uint64(rest[0])<<24 | uint64(rest[1])<<16 | uint64(rest[2])<<8 | uint64(rest[3]), rest[4:], nil
		default:
			return 0, nil, fmt.Errorf("unsupported CBOR length encoding (arg=%d)", arg)
		}
	}

	switch major {
	case 0: // unsigned int
		v, r, err := readLength()
		return v, r, err
	case 2: // byte string
		n, r, err := readLength()
		if err != nil {
			return nil, nil, err
		}
		if uint64(len(r)) < n {
			return nil, nil, fmt.Errorf("truncated byte string: want %d, have %d", n, len(r))
		}
		return append([]byte{}, r[:n]...), r[n:], nil
	case 3: // text string
		n, r, err := readLength()
		if err != nil {
			return nil, nil, err
		}
		if uint64(len(r)) < n {
			return nil, nil, fmt.Errorf("truncated text string: want %d, have %d", n, len(r))
		}
		return string(r[:n]), r[n:], nil
	case 4: // array
		n, r, err := readLength()
		if err != nil {
			return nil, nil, err
		}
		items := make([]interface{}, 0, n)
		for i := uint64(0); i < n; i++ {
			var item interface{}
			item, r, err = decodeCBORItem(r)
			if err != nil {
				return nil, nil, err
			}
			items = append(items, item)
		}
		return items, r, nil
	case 5: // map
		n, r, err := readLength()
		if err != nil {
			return nil, nil, err
		}
		m := make(map[uint64]interface{}, n)
		for i := uint64(0); i < n; i++ {
			var keyVal, val interface{}
			keyVal, r, err = decodeCBORItem(r)
			if err != nil {
				return nil, nil, err
			}
			key, ok := keyVal.(uint64)
			if !ok {
				return nil, nil, fmt.Errorf("unsupported non-uint CBOR map key")
			}
			val, r, err = decodeCBORItem(r)
			if err != nil {
				return nil, nil, err
			}
			m[key] = val
		}
		return m, r, nil
	case 6: // tag
		tag, r, err := readLength()
		if err != nil {
			return nil, nil, err
		}
		inner, r, err := decodeCBORItem(r)
		if err != nil {
			return nil, nil, err
		}
		return cborTag{tag: tag, value: inner}, r, nil
	default:
		return nil, nil, fmt.Errorf("unsupported CBOR major type %d", major)
	}
}

// URFrame is one decoded "ur:TYPE/BYTEWORDS" or "ur:TYPE/i-of-m/BYTEWORDS" QR
// frame. PartIndex/PartTotal are 1/1 for a single-part UR.
type URFrame struct {
	Type      string
	PartIndex int
	PartTotal int
	MsgCRC    uint32
	Fragment  []byte
}

// DecodeURFrame parses one scanned QR's text as a UR frame, verifying its
// CRC32 checksum. It is the inverse of the encoding GenerateAnimatedQRFrames
// (and the single-part path in BuildUnsignedTxEIP4527) performs.
func DecodeURFrame(urString string) (URFrame, error) {
	if !strings.HasPrefix(urString, "ur:") {
		return URFrame{}, fmt.Errorf("not a UR string")
	}
	rest := urString[3:]
	segments := strings.Split(rest, "/")

	var urType, bwStr string
	partIndex, partTotal := 1, 1
	switch len(segments) {
	case 2:
		urType, bwStr = segments[0], segments[1]
	case 3:
		urType, bwStr = segments[0], segments[2]
		var n, total int
		if _, err := fmt.Sscanf(segments[1], "%d-%d", &n, &total); err != nil {
			return URFrame{}, fmt.Errorf("invalid sequence component %q: %w", segments[1], err)
		}
		partIndex, partTotal = n, total
	default:
		return URFrame{}, fmt.Errorf("malformed UR string")
	}

	payload, err := decodeBytewordsMinimal(strings.ToLower(bwStr))
	if err != nil {
		return URFrame{}, fmt.Errorf("bytewords decode: %w", err)
	}
	if len(payload) < 5 {
		return URFrame{}, fmt.Errorf("UR payload too short")
	}
	body := payload[:len(payload)-4]
	storedCRC := uint32(payload[len(payload)-4])<<24 |
		uint32(payload[len(payload)-3])<<16 |
		uint32(payload[len(payload)-2])<<8 |
		uint32(payload[len(payload)-1])
	if crc32.ChecksumIEEE(body) != storedCRC {
		return URFrame{}, fmt.Errorf("CRC32 mismatch in UR frame")
	}

	if partTotal == 1 {
		return URFrame{Type: urType, PartIndex: 1, PartTotal: 1, MsgCRC: crc32.ChecksumIEEE(body), Fragment: body}, nil
	}

	// Multi-part: body is CBOR array(5)[seqNum, seqLen, msgLen, msgCRC, fragment].
	item, _, err := decodeCBORItem(body)
	if err != nil {
		return URFrame{}, fmt.Errorf("multi-part body decode: %w", err)
	}
	arr, ok := item.([]interface{})
	if !ok || len(arr) != 5 {
		return URFrame{}, fmt.Errorf("multi-part body is not a 5-element array")
	}
	msgCRC64, ok := arr[3].(uint64)
	if !ok {
		return URFrame{}, fmt.Errorf("multi-part msgCRC field is not a uint")
	}
	fragment, ok := arr[4].([]byte)
	if !ok {
		return URFrame{}, fmt.Errorf("multi-part fragment field is not bytes")
	}
	return URFrame{Type: urType, PartIndex: partIndex, PartTotal: partTotal, MsgCRC: uint32(msgCRC64), Fragment: fragment}, nil
}

// URReassembler accumulates sequential (non-fountain) UR frames belonging to
// one multi-part message until all parts have arrived. A single-part frame
// completes immediately on the first AddFrame call.
type URReassembler struct {
	urType string
	msgCRC uint32
	total  int
	parts  map[int][]byte
}

// NewURReassembler starts a reassembly session for the message that first
// produced f.
func NewURReassembler(f URFrame) *URReassembler {
	r := &URReassembler{urType: f.Type, msgCRC: f.MsgCRC, total: f.PartTotal, parts: make(map[int][]byte)}
	return r
}

// Matches reports whether f belongs to the message this reassembler is
// already collecting parts for.
func (r *URReassembler) Matches(f URFrame) bool {
	return r != nil && r.urType == f.Type && r.msgCRC == f.MsgCRC
}

// AddFrame records f's fragment and, once every part 1..total has arrived,
// returns the fully reassembled message bytes with complete=true.
func (r *URReassembler) AddFrame(f URFrame) ([]byte, bool, error) {
	if f.PartTotal == 1 {
		return f.Fragment, true, nil
	}
	r.parts[f.PartIndex] = f.Fragment
	if len(r.parts) < r.total {
		return nil, false, nil
	}
	var assembled []byte
	for i := 1; i <= r.total; i++ {
		frag, ok := r.parts[i]
		if !ok {
			return nil, false, nil
		}
		assembled = append(assembled, frag...)
	}
	if crc32.ChecksumIEEE(assembled) != r.msgCRC {
		return nil, false, fmt.Errorf("reassembled message CRC32 mismatch")
	}
	return assembled, true, nil
}

// DecodeEthSignature parses an EIP-4527 eth-signature CBOR map: key 1 is the
// tag(37) 16-byte request-id, key 2 is the 65-byte raw signature (r||s||v).
func DecodeEthSignature(cborData []byte) (requestID [16]byte, signature [65]byte, err error) {
	item, _, err := decodeCBORItem(cborData)
	if err != nil {
		return requestID, signature, fmt.Errorf("eth-signature decode: %w", err)
	}
	m, ok := item.(map[uint64]interface{})
	if !ok {
		return requestID, signature, fmt.Errorf("eth-signature payload is not a CBOR map")
	}

	reqTag, ok := m[1].(cborTag)
	if !ok || reqTag.tag != 37 {
		return requestID, signature, fmt.Errorf("eth-signature missing tag(37) request-id")
	}
	reqBytes, ok := reqTag.value.([]byte)
	if !ok || len(reqBytes) != 16 {
		return requestID, signature, fmt.Errorf("eth-signature request-id is not 16 bytes")
	}
	copy(requestID[:], reqBytes)

	sigBytes, ok := m[2].([]byte)
	if !ok || len(sigBytes) != 65 {
		return requestID, signature, fmt.Errorf("eth-signature signature field is not 65 bytes")
	}
	copy(signature[:], sigBytes)

	return requestID, signature, nil
}

// ParsePackagedTxJSON parses the JSON produced by BuildUnsignedTxEIP4527 (the
// text held in the model's txResultHex/txApproveJSON/txSwapJSON fields) back
// into typed fields, so a scanned-back eth-signature can be recombined with
// the transaction the wallet originally packaged.
func ParsePackagedTxJSON(jsonStr string) (to common.Address, value *big.Int, nonce uint64, tip, maxFee *big.Int, gasLimit uint64, chainID *big.Int, data []byte, requestID [16]byte, err error) {
	var fields map[string]string
	if err = json.Unmarshal([]byte(jsonStr), &fields); err != nil {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, fmt.Errorf("parse packaged tx JSON: %w", err)
	}

	parseHexBig := func(key string) (*big.Int, error) {
		s, ok := fields[key]
		if !ok {
			return nil, fmt.Errorf("missing field %q", key)
		}
		v, ok := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
		if !ok {
			return nil, fmt.Errorf("invalid hex value for %q: %q", key, s)
		}
		return v, nil
	}

	toStr, ok := fields["to"]
	if !ok {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, fmt.Errorf("missing field %q", "to")
	}
	to = common.HexToAddress(toStr)

	if value, err = parseHexBig("value"); err != nil {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, err
	}
	nonceBig, err := parseHexBig("nonce")
	if err != nil {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, err
	}
	nonce = nonceBig.Uint64()
	if tip, err = parseHexBig("maxPriorityFeePerGas"); err != nil {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, err
	}
	if maxFee, err = parseHexBig("maxFeePerGas"); err != nil {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, err
	}
	gasLimitBig, err := parseHexBig("gasLimit")
	if err != nil {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, err
	}
	gasLimit = gasLimitBig.Uint64()
	if chainID, err = parseHexBig("chainId"); err != nil {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, err
	}
	if dataStr, ok := fields["data"]; ok {
		if data, err = hex.DecodeString(strings.TrimPrefix(dataStr, "0x")); err != nil {
			return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, fmt.Errorf("invalid hex value for %q: %w", "data", err)
		}
	}
	reqIDStr, ok := fields["requestId"]
	if !ok {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, fmt.Errorf("missing field %q", "requestId")
	}
	reqIDBytes, err := hex.DecodeString(reqIDStr)
	if err != nil || len(reqIDBytes) != 16 {
		return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, fmt.Errorf("invalid requestId %q", reqIDStr)
	}
	copy(requestID[:], reqIDBytes)

	return to, value, nonce, tip, maxFee, gasLimit, chainID, data, requestID, nil
}

// UnsignedTxRLPHex re-encodes a packaged tx JSON (as produced by
// BuildUnsignedTxEIP4527) into its unsigned EIP-1559 serialization,
// 0x02 || rlp([...]) — the same bytes carried in the eth-sign-request QR.
func UnsignedTxRLPHex(txJSON string) (string, error) {
	to, value, nonce, tip, maxFee, gasLimit, chainID, data, _, err := ParsePackagedTxJSON(txJSON)
	if err != nil {
		return "", err
	}
	rlpBytes, err := rlp.EncodeToBytes(&rlpEIP1559UnsignedTx{
		ChainID:              chainID,
		Nonce:                nonce,
		MaxPriorityFeePerGas: tip,
		MaxFeePerGas:         maxFee,
		Gas:                  gasLimit,
		To:                   to,
		Value:                value,
		Data:                 data,
		AccessList:           []struct{}{},
	})
	if err != nil {
		return "", err
	}
	return "0x02" + hex.EncodeToString(rlpBytes), nil
}

// CastMktxCommand renders a packaged tx as a Foundry `cast mktx` command that
// builds and signs the same EIP-1559 tx, printing raw hex ready to broadcast.
// Numbers are decimal since cast rejects hex for its gas price flags; calldata
// is passed as cast's raw-hex SIG argument.
func CastMktxCommand(txJSON string) (string, error) {
	to, value, nonce, tip, maxFee, gasLimit, chainID, data, _, err := ParsePackagedTxJSON(txJSON)
	if err != nil {
		return "", err
	}
	cmd := fmt.Sprintf("cast mktx --interactive --chain %s --nonce %d --gas-limit %d --priority-gas-price %s --gas-price %s --value %s %s",
		chainID, nonce, gasLimit, tip, maxFee, value, to.Hex())
	if len(data) > 0 {
		cmd += " 0x" + hex.EncodeToString(data)
	}
	return cmd, nil
}

// AssembleSignedTx recombines a 65-byte EIP-4527 eth-signature (r||s||v)
// with the EIP-1559 transaction fields the wallet originally packaged, and
// returns the final signed transaction as 0x-prefixed raw hex, ready to feed
// through the same review/broadcast path as a pasted signed transaction. No
// signing happens here — the signature was already produced by the user's
// own offline signer; this only assembles the bytes.
func AssembleSignedTx(chainID *big.Int, nonce uint64, tip, maxFee *big.Int, gasLimit uint64, to common.Address, value *big.Int, data []byte, signature [65]byte) (string, error) {
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: tip,
		GasFeeCap: maxFee,
		Gas:       gasLimit,
		To:        &to,
		Value:     value,
		Data:      data,
	})

	sig := make([]byte, 65)
	copy(sig, signature[:])
	if sig[64] >= 27 {
		sig[64] -= 27
	}

	signer := types.LatestSignerForChainID(chainID)
	signedTx, err := tx.WithSignature(signer, sig)
	if err != nil {
		return "", fmt.Errorf("apply signature: %w", err)
	}

	rawBytes, err := signedTx.MarshalBinary()
	if err != nil {
		return "", fmt.Errorf("encode signed tx: %w", err)
	}
	return "0x" + hex.EncodeToString(rawBytes), nil
}