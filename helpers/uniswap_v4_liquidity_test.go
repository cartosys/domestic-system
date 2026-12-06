package helpers

import (
	"context"
	"encoding/hex"
	"math"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

func TestV4LiquiditySqrtPriceAtTickKnownValues(t *testing.T) {
	cases := map[int32]string{
		0:         "79228162514264337593543950336",
		V4MinTick: "4295128739",
		V4MaxTick: "1461446703485210103287273052203988822378723970342",
	}
	for tick, want := range cases {
		if got := SqrtPriceAtTick(tick).String(); got != want {
			t.Errorf("tick %d: got %s want %s", tick, got, want)
		}
	}
}

func TestV4LiquiditySqrtPriceAtTickMatchesFloat(t *testing.T) {
	q := new(big.Float).SetInt(q96)
	for tick := int32(-880000); tick <= 880000; tick += 7919 {
		got, _ := new(big.Float).Quo(new(big.Float).SetInt(SqrtPriceAtTick(tick)), q).Float64()
		want := math.Pow(1.0001, float64(tick)/2)
		if math.Abs(got-want)/want > 1e-9 {
			t.Fatalf("tick %d: got %g want %g", tick, got, want)
		}
	}
}

// slot0 of the mainnet ETH/AAVE 0.3% V4 pool as read on 2026-12-06:
// tick 28428, sqrtPriceX96 328215284912366829261210074583.
func TestV4LiquiditySqrtPriceBracketsRealSlot0(t *testing.T) {
	sp, _ := new(big.Int).SetString("328215284912366829261210074583", 10)
	if SqrtPriceAtTick(28428).Cmp(sp) > 0 || SqrtPriceAtTick(28429).Cmp(sp) <= 0 {
		t.Fatalf("sqrtPrice %s not in [tick 28428, tick 28429)", sp)
	}
}

func TestV4LiquidityPercentRange(t *testing.T) {
	lower, upper := V4PercentRangeTicks(28428, 0.05, 60)
	if lower%60 != 0 || upper%60 != 0 {
		t.Fatalf("ticks not snapped: %d %d", lower, upper)
	}
	pLo := math.Pow(1.0001, float64(lower-28428))
	pHi := math.Pow(1.0001, float64(upper-28428))
	if pLo > 0.95 || pLo < 0.94 || pHi < 1.05 || pHi > 1.06 {
		t.Fatalf("range %d..%d is %.4f..%.4f of current, want ≈0.95..1.05", lower, upper, pLo, pHi)
	}
	// Negative ticks snap outward too.
	lo, hi := V4PercentRangeTicks(-28428, 0.05, 60)
	if lo > -28428-487 || hi < -28428+487 || lo%60 != 0 || hi%60 != 0 {
		t.Fatalf("negative range %d..%d", lo, hi)
	}
}

func TestV4LiquiditySnapClampsFullRange(t *testing.T) {
	if got := SnapTickDown(V4MinTick, 60); got != -887220 {
		t.Errorf("min usable: %d", got)
	}
	if got := SnapTickUp(V4MaxTick, 60); got != 887220 {
		t.Errorf("max usable: %d", got)
	}
}

func TestV4LiquidityRoundTrip(t *testing.T) {
	sqrtP := SqrtPriceAtTick(28428)
	lower, upper := V4PercentRangeTicks(28428, 0.05, 60)
	sqrtA, sqrtB := SqrtPriceAtTick(lower), SqrtPriceAtTick(upper)
	oneEth := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

	l := LiquidityForAmount0(sqrtP, sqrtB, oneEth)
	a0, a1 := AmountsForLiquidity(sqrtP, sqrtA, sqrtB, l)
	if a0.Cmp(oneEth) > 0 || new(big.Int).Sub(oneEth, a0).Cmp(big.NewInt(1e6)) > 0 {
		t.Fatalf("amount0 %s should be just under 1 ETH", a0)
	}
	// In-range ±5% around ~17.16 AAVE/ETH: AAVE side should be roughly 17 AAVE.
	aave, _ := new(big.Float).Quo(new(big.Float).SetInt(a1), new(big.Float).SetInt(oneEth)).Float64()
	if aave < 10 || aave > 25 {
		t.Fatalf("amount1 %.4f AAVE out of expected band", aave)
	}
	// Feeding both amounts back gives the same (or lower) liquidity.
	if l2 := LiquidityForAmounts(sqrtP, sqrtA, sqrtB, a0, a1); l2.Cmp(l) > 0 {
		t.Fatalf("liquidity grew on round trip: %s > %s", l2, l)
	}
	// Range entirely above price → token0 only.
	_, only1 := AmountsForLiquidity(SqrtPriceAtTick(lower-600), sqrtA, sqrtB, l)
	if only1.Sign() != 0 {
		t.Fatalf("expected no token1 below range, got %s", only1)
	}
}

func TestV4LiquidityMintCalldata(t *testing.T) {
	key := V4PoolKey{Currency1: common.HexToAddress("0x7Fc66500c84A76Ad7e9c93437bFc5Ac33E2DDaE9"), Fee: 3000, TickSpacing: 60}
	p := V4MintParams{Key: key, TickLower: 27960, TickUpper: 28920, Liquidity: big.NewInt(1e18),
		Amount0Max: big.NewInt(1e18), Amount1Max: big.NewInt(2e18), Owner: common.HexToAddress("0x01")}
	data, err := BuildV4MintCalldata(p, big.NewInt(1))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(data[:4]) != "ac9650d8" { // multicall(bytes[])
		t.Fatalf("selector %x", data[:4])
	}
	p.InitSqrtPriceX96 = SqrtPriceAtTick(28428)
	withInit, err := BuildV4MintCalldata(p, big.NewInt(1))
	if err != nil || len(withInit) <= len(data) {
		t.Fatalf("initializePool not prepended: err=%v", err)
	}
}

func TestV4LiquidityCreatePoolLive(t *testing.T) {
	url := os.Getenv("ETH_RPC_URL")
	if url == "" {
		t.Skip("ETH_RPC_URL not set")
	}
	key := V4PoolKey{Currency1: common.HexToAddress("0x7Fc66500c84A76Ad7e9c93437bFc5Ac33E2DDaE9"), Fee: 3000, TickSpacing: 60}
	st, err := CheckV4Pool(url, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("poolId=%s exists=%v tick=%d price=%.4f AAVE/ETH", st.PoolID.Hex(), st.Exists, st.Tick, V4TickToPrice(st.Tick, 18, 18))
	if st.PoolID.Hex() != "0x1c60dc7ce348dc9f1e8992c027350acfda4ba66e2365aa87cbdd98c490185088" {
		t.Fatalf("pool id mismatch")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	key.Fee, key.TickSpacing = 10000, 200
	price, src, ok := V4ReferencePrice(ctx, url, key, 18, 18)
	t.Logf("reference price for 1%% tier: %.4f AAVE/ETH from %s (ok=%v)", price, src, ok)
	if !ok || price < 1 || price > 1000 {
		t.Fatalf("implausible reference price %.4f (ok=%v)", price, ok)
	}
}
