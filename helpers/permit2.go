package helpers

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"charm-wallet-tui/rpc"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
)

// Universal Router command for an embedded Permit2 signature
// (universal-router contracts/libraries/Commands.sol).
const URCommandPermit2Permit byte = 0x0a

// Permit2Details is one token allowance a Permit2 signature grants.
type Permit2Details struct {
	Token      common.Address
	Amount     *big.Int // uint160
	Expiration uint64   // uint48 unix seconds: when the granted allowance lapses
	Nonce      uint64   // uint48: Permit2's current nonce for (owner, token, spender)
}

// Permit2Request is an off-chain Permit2 allowance grant to Spender. One
// Details entry is a PermitSingle; more than one is a PermitBatch.
type Permit2Request struct {
	ChainID     *big.Int
	Details     []Permit2Details
	Spender     common.Address
	SigDeadline *big.Int // the signature is only usable until this unix time
}

func (r Permit2Request) batch() bool { return len(r.Details) > 1 }

var permit2Types = apitypes.Types{
	"EIP712Domain": {
		{Name: "name", Type: "string"},
		{Name: "chainId", Type: "uint256"},
		{Name: "verifyingContract", Type: "address"},
	},
	"PermitDetails": {
		{Name: "token", Type: "address"},
		{Name: "amount", Type: "uint160"},
		{Name: "expiration", Type: "uint48"},
		{Name: "nonce", Type: "uint48"},
	},
	"PermitSingle": {
		{Name: "details", Type: "PermitDetails"},
		{Name: "spender", Type: "address"},
		{Name: "sigDeadline", Type: "uint256"},
	},
	"PermitBatch": {
		{Name: "details", Type: "PermitDetails[]"},
		{Name: "spender", Type: "address"},
		{Name: "sigDeadline", Type: "uint256"},
	},
}

func (r Permit2Request) message() map[string]interface{} {
	details := make([]interface{}, len(r.Details))
	for i, d := range r.Details {
		details[i] = map[string]interface{}{
			"token":      d.Token.Hex(),
			"amount":     d.Amount.String(),
			"expiration": fmt.Sprint(d.Expiration),
			"nonce":      fmt.Sprint(d.Nonce),
		}
	}
	msg := map[string]interface{}{
		"spender":     r.Spender.Hex(),
		"sigDeadline": r.SigDeadline.String(),
	}
	if r.batch() {
		msg["details"] = details
	} else {
		msg["details"] = details[0]
	}
	return msg
}

func (r Permit2Request) primaryType() string {
	if r.batch() {
		return "PermitBatch"
	}
	return "PermitSingle"
}

// TypedData returns the EIP-712 typed data for this request.
func (r Permit2Request) TypedData() apitypes.TypedData {
	types := apitypes.Types{"EIP712Domain": permit2Types["EIP712Domain"], "PermitDetails": permit2Types["PermitDetails"]}
	types[r.primaryType()] = permit2Types[r.primaryType()]
	return apitypes.TypedData{
		Types:       types,
		PrimaryType: r.primaryType(),
		Domain: apitypes.TypedDataDomain{
			Name:              "Permit2",
			ChainId:           (*math.HexOrDecimal256)(r.ChainID),
			VerifyingContract: rpc.Permit2Address.Hex(),
		},
		Message: r.message(),
	}
}

// TypedDataJSON renders the typed data for `cast wallet sign --data`. Built
// by hand rather than json.Marshal(TypedData): apitypes serializes empty
// version/salt as "" fields, which a signer may treat as present and hash
// into a different domain separator.
func (r Permit2Request) TypedDataJSON() (string, error) {
	td := r.TypedData()
	out := map[string]interface{}{
		"types":       td.Types,
		"primaryType": td.PrimaryType,
		"domain": map[string]interface{}{
			"name":              "Permit2",
			"chainId":           r.ChainID.Uint64(),
			"verifyingContract": rpc.Permit2Address.Hex(),
		},
		"message": td.Message,
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// Hash returns the EIP-712 digest a signer signs for this request.
func (r Permit2Request) Hash() (common.Hash, error) {
	h, _, err := apitypes.TypedDataAndHash(r.TypedData())
	if err != nil {
		return common.Hash{}, err
	}
	return common.BytesToHash(h), nil
}

// ParsePermit2Signature decodes a 65-byte hex signature, normalizing v to
// 27/28 (what Permit2's SignatureVerification expects).
func ParsePermit2Signature(s string) ([]byte, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "0x")
	sig := common.FromHex("0x" + s)
	if len(sig) != 65 {
		return nil, fmt.Errorf("signature must be 65 bytes, got %d", len(sig))
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return sig, nil
}

// VerifyPermit2Signature checks that sig over this request was made by owner.
func (r Permit2Request) VerifyPermit2Signature(sig []byte, owner common.Address) error {
	h, err := r.Hash()
	if err != nil {
		return fmt.Errorf("hash typed data: %w", err)
	}
	rsv := append([]byte{}, sig...)
	if len(rsv) != 65 {
		return fmt.Errorf("signature must be 65 bytes, got %d", len(rsv))
	}
	if rsv[64] >= 27 {
		rsv[64] -= 27
	}
	pub, err := crypto.SigToPub(h.Bytes(), rsv)
	if err != nil {
		return fmt.Errorf("recover signer: %w", err)
	}
	if signer := crypto.PubkeyToAddress(*pub); signer != owner {
		return fmt.Errorf("signature is from %s, not the active wallet %s", signer.Hex(), owner.Hex())
	}
	return nil
}

// ---- ABI encoding of the permit for the action tx ----

type permitDetailsABI struct {
	Token      common.Address
	Amount     *big.Int
	Expiration *big.Int
	Nonce      *big.Int
}

type permitSingleABI struct {
	Details     permitDetailsABI
	Spender     common.Address
	SigDeadline *big.Int
}

type permitBatchABI struct {
	Details     []permitDetailsABI
	Spender     common.Address
	SigDeadline *big.Int
}

var (
	permitDetailsComps = []abi.ArgumentMarshaling{
		{Name: "token", Type: "address"}, {Name: "amount", Type: "uint160"},
		{Name: "expiration", Type: "uint48"}, {Name: "nonce", Type: "uint48"},
	}
	permitSingleType = mustType("tuple", []abi.ArgumentMarshaling{
		{Name: "details", Type: "tuple", Components: permitDetailsComps},
		{Name: "spender", Type: "address"}, {Name: "sigDeadline", Type: "uint256"},
	})
	permitBatchType = mustType("tuple", []abi.ArgumentMarshaling{
		{Name: "details", Type: "tuple[]", Components: permitDetailsComps},
		{Name: "spender", Type: "address"}, {Name: "sigDeadline", Type: "uint256"},
	})
	addressType = mustType("address", nil)
	bytesType   = mustType("bytes", nil)

	// Permit2Forwarder.permit / permitBatch, inherited by the V4 PositionManager.
	posMgrPermitMethod = abi.NewMethod("permit", "permit", abi.Function, "payable", false, true, abi.Arguments{{Type: addressType}, {Type: permitSingleType}, {Type: bytesType}}, abi.Arguments{{Type: bytesType}})
	// Permit2's own batch entry point is an overload named permit, so its
	// selector differs from the PositionManager's permitBatch.
	permit2BatchMethod      = abi.NewMethod("permit", "permit", abi.Function, "nonpayable", false, false, abi.Arguments{{Type: addressType}, {Type: permitBatchType}, {Type: bytesType}}, nil)
	posMgrPermitBatchMethod = abi.NewMethod("permitBatch", "permitBatch", abi.Function, "payable", false, true, abi.Arguments{{Type: addressType}, {Type: permitBatchType}, {Type: bytesType}}, abi.Arguments{{Type: bytesType}})
)

func (r Permit2Request) detailsABI() []permitDetailsABI {
	out := make([]permitDetailsABI, len(r.Details))
	for i, d := range r.Details {
		out[i] = permitDetailsABI{d.Token, d.Amount, new(big.Int).SetUint64(d.Expiration), new(big.Int).SetUint64(d.Nonce)}
	}
	return out
}

// EncodeURPermit2Permit encodes the Universal Router PERMIT2_PERMIT input:
// abi.encode(PermitSingle, bytes signature).
func (r Permit2Request) EncodeURPermit2Permit(sig []byte) ([]byte, error) {
	if r.batch() {
		return nil, fmt.Errorf("universal router swap permits a single token")
	}
	return abi.Arguments{{Type: permitSingleType}, {Type: bytesType}}.Pack(
		permitSingleABI{r.detailsABI()[0], r.Spender, r.SigDeadline}, sig)
}

// EncodePositionManagerPermit encodes PositionManager.permit (one token) or
// permitBatch (two tokens) calldata, for the first call of its multicall.
func (r Permit2Request) EncodePositionManagerPermit(owner common.Address, sig []byte) ([]byte, error) {
	var (
		args []byte
		err  error
		id   []byte
	)
	if r.batch() {
		id = posMgrPermitBatchMethod.ID
		args, err = posMgrPermitBatchMethod.Inputs.Pack(owner, permitBatchABI{r.detailsABI(), r.Spender, r.SigDeadline}, sig)
	} else {
		id = posMgrPermitMethod.ID
		args, err = posMgrPermitMethod.Inputs.Pack(owner, permitSingleABI{r.detailsABI()[0], r.Spender, r.SigDeadline}, sig)
	}
	if err != nil {
		return nil, err
	}
	return append(append([]byte{}, id...), args...), nil
}

// EncodePermit2Permit encodes a direct call to Permit2.permit (single or
// batch overload), used to simulate the signature with eth_call before
// packaging.
func (r Permit2Request) EncodePermit2Permit(owner common.Address, sig []byte) ([]byte, error) {
	if !r.batch() {
		return r.EncodePositionManagerPermit(owner, sig) // same signature and selector
	}
	args, err := permit2BatchMethod.Inputs.Pack(owner, permitBatchABI{r.detailsABI(), r.Spender, r.SigDeadline}, sig)
	if err != nil {
		return nil, err
	}
	return append(append([]byte{}, permit2BatchMethod.ID...), args...), nil
}
