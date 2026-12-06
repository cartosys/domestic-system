package helpers

import (
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// Anvil default account #0, whose public test key signed the vectors below
// with `cast wallet sign --private-key <key> --data --from-file <json>`, the
// JSON being TypedDataJSON() of permit2VectorRequests.
var anvilAccount0 = common.HexToAddress("0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")

const (
	castSigSingle = "0x1b7625cdf46a940fa6fa57ebfa2caa6aae3c19ffa3dc78ec6613137cd483bf842bbf72ff1c426e55da500b2d25c9ead4c3a1650ce40601b49b5dfe7ca775af851b"
	castSigBatch  = "0x4b277d7c49b492df2929f266ac56456607a10e1cb0bb8b1fb774a3d30cefd9630f0cc640777c11f98a1f85165df5fb1c3d78b36263313bfd1f3557f0da600c6f1c"
)

func permit2VectorRequests() (single, batch Permit2Request) {
	aave := common.HexToAddress("0x7Fc66500c84A76Ad7e9c93437bFc5Ac33E2DDaE9")
	dai := common.HexToAddress("0x6B175474E89094C44Da98b954EedeAC495271d0F")
	one, _ := new(big.Int).SetString("1000000000000000000", 10)
	single = Permit2Request{ChainID: big.NewInt(1), Spender: common.HexToAddress("0x66a9893cc07d91d95644aedd05d03f95e1dba8af"),
		SigDeadline: big.NewInt(1700001800), Details: []Permit2Details{{Token: aave, Amount: one, Expiration: 1700001800, Nonce: 3}}}
	batch = Permit2Request{ChainID: big.NewInt(1), Spender: common.HexToAddress("0xbD216513d74C8cf14cf4747E6AaA6420FF64ee9E"),
		SigDeadline: big.NewInt(1700001800), Details: []Permit2Details{
			{Token: aave, Amount: one, Expiration: 1700001800, Nonce: 0},
			{Token: dai, Amount: new(big.Int).Mul(one, big.NewInt(1500)), Expiration: 1700001800, Nonce: 7}}}
	return single, batch
}

// The Go-built typed data must hash to exactly what cast signed.
func TestPermit2CastSignaturesRecover(t *testing.T) {
	single, batch := permit2VectorRequests()
	for name, c := range map[string]struct {
		r   Permit2Request
		sig string
	}{"single": {single, castSigSingle}, "batch": {batch, castSigBatch}} {
		sig, err := ParsePermit2Signature(c.sig)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := c.r.VerifyPermit2Signature(sig, anvilAccount0); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPermit2SignatureRejectsTamperingAndWrongOwner(t *testing.T) {
	single, _ := permit2VectorRequests()
	sig, _ := ParsePermit2Signature(castSigSingle)

	tampered := single
	tampered.Details = []Permit2Details{single.Details[0]}
	tampered.Details[0].Amount = new(big.Int).Add(single.Details[0].Amount, big.NewInt(1))
	if err := tampered.VerifyPermit2Signature(sig, anvilAccount0); err == nil {
		t.Error("tampered amount still verified")
	}
	if err := single.VerifyPermit2Signature(sig, common.HexToAddress("0x01")); err == nil {
		t.Error("wrong owner still verified")
	}
	if _, err := ParsePermit2Signature("0x1234"); err == nil {
		t.Error("short signature accepted")
	}
}

func TestPermit2Encoders(t *testing.T) {
	single, batch := permit2VectorRequests()
	sig, _ := ParsePermit2Signature(castSigSingle)

	// Selectors from `cast sig` for Permit2Forwarder.permit / permitBatch.
	p, err := single.EncodePositionManagerPermit(anvilAccount0, sig)
	if err != nil || hex.EncodeToString(p[:4]) != "2b67b570" {
		t.Fatalf("permit selector %x err %v", p[:4], err)
	}
	pb, err := batch.EncodePositionManagerPermit(anvilAccount0, sig)
	if err != nil || hex.EncodeToString(pb[:4]) != "002a3e3a" {
		t.Fatalf("permitBatch selector %x err %v", pb[:4], err)
	}

	// Direct Permit2.permit overloads (for simulation).
	d1, _ := single.EncodePermit2Permit(anvilAccount0, sig)
	d2, _ := batch.EncodePermit2Permit(anvilAccount0, sig)
	if hex.EncodeToString(d1[:4]) != "2b67b570" || hex.EncodeToString(d2[:4]) != "2a2d80d1" {
		t.Fatalf("Permit2 direct selectors %x / %x", d1[:4], d2[:4])
	}

	// UR PERMIT2_PERMIT input: PermitSingle inline (6 words), bytes offset,
	// then length + 65-byte signature padded to 3 words.
	in, err := single.EncodeURPermit2Permit(sig)
	if err != nil {
		t.Fatal(err)
	}
	if len(in) != 32*(6+1+1+3) {
		t.Fatalf("UR permit input is %d bytes", len(in))
	}
	if off := new(big.Int).SetBytes(in[6*32 : 7*32]); off.Int64() != 7*32 {
		t.Fatalf("bytes offset %s, want 224", off)
	}
	if _, err := batch.EncodeURPermit2Permit(sig); err == nil {
		t.Error("UR accepted a batch permit")
	}
}
