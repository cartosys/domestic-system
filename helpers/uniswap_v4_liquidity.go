package helpers

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// V4 tick bounds and the fee-tier → tickSpacing mapping the Uniswap web UI uses.
const (
	V4MinTick int32 = -887272
	V4MaxTick int32 = 887272
)

// V4FeeTier is one selectable fee tier on the Create Pool screen.
type V4FeeTier struct {
	Fee         uint32 // hundredths of a bip (3000 = 0.3%)
	TickSpacing int32
	Label       string
}

// V4FeeTiers lists the standard tiers in the order the web UI shows them.
var V4FeeTiers = []V4FeeTier{
	{Fee: 100, TickSpacing: 1, Label: "0.01%"},
	{Fee: 500, TickSpacing: 10, Label: "0.05%"},
	{Fee: 3000, TickSpacing: 60, Label: "0.3%"},
	{Fee: 10000, TickSpacing: 200, Label: "1%"},
}

// V4 PositionManager action codes (v4-periphery src/libraries/Actions.sol).
const (
	v4ActionMintPosition byte = 0x02
	v4ActionBurnPosition byte = 0x03
	v4ActionSettlePair   byte = 0x0d
	v4ActionTakePair     byte = 0x11
	v4ActionSweep        byte = 0x14
)

var (
	q96        = new(big.Int).Lsh(big.NewInt(1), 96)
	maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

	// TickMath.getSqrtPriceAtTick magic constants, indexed by bit of |tick|.
	tickMathRatios = func() []*big.Int {
		hexes := []string{
			"fffcb933bd6fad37aa2d162d1a594001",
			"fff97272373d413259a46990580e213a",
			"fff2e50f5f656932ef12357cf3c7fdcc",
			"ffe5caca7e10e4e61c3624eaa0941cd0",
			"ffcb9843d60f6159c9db58835c926644",
			"ff973b41fa98c081472e6896dfb254c0",
			"ff2ea16466c96a3843ec78b326b52861",
			"fe5dee046a99a2a811c461f1969c3053",
			"fcbe86c7900a88aedcffc83b479aa3a4",
			"f987a7253ac413176f2b074cf7815e54",
			"f3392b0822b70005940c7a398e4b70f3",
			"e7159475a2c29b7443b29c7fa6e889d9",
			"d097f3bdfd2022b8845ad8f792aa5825",
			"a9f746462d870fdf8a65dc1f90e061e5",
			"70d869a156d2a1b890bb3df62baf32f7",
			"31be135f97d08fd981231505542fcfa6",
			"9aa508b5b7a84e1c677de54f3e99bc9",
			"5d6af8dedb81196699c329225ee604",
			"2216e584f5fa1ea926041bedfe98",
			"48a170391f7dc42444e8fa2",
		}
		out := make([]*big.Int, len(hexes))
		for i, h := range hexes {
			out[i], _ = new(big.Int).SetString(h, 16)
		}
		return out
	}()
)

// SqrtPriceAtTick is a port of TickMath.getSqrtPriceAtTick: the exact Q64.96
// sqrt price the pool contracts use for a tick.
func SqrtPriceAtTick(tick int32) *big.Int {
	abs := tick
	if abs < 0 {
		abs = -abs
	}
	ratio := new(big.Int).Lsh(big.NewInt(1), 128)
	if abs&1 != 0 {
		ratio.Set(tickMathRatios[0])
	}
	for bit := 1; bit < len(tickMathRatios); bit++ {
		if abs&(1<<bit) != 0 {
			ratio.Mul(ratio, tickMathRatios[bit])
			ratio.Rsh(ratio, 128)
		}
	}
	if tick > 0 {
		ratio.Div(maxUint256, ratio)
	}
	rem := new(big.Int).And(ratio, big.NewInt(0xffffffff))
	ratio.Rsh(ratio, 32)
	if rem.Sign() != 0 {
		ratio.Add(ratio, big.NewInt(1))
	}
	return ratio
}

// V4MinUsableTick / V4MaxUsableTick are the full-range bounds for a tickSpacing.
func V4MinUsableTick(spacing int32) int32 { return (V4MinTick / spacing) * spacing }
func V4MaxUsableTick(spacing int32) int32 { return (V4MaxTick / spacing) * spacing }

// V4PriceToTick converts a human price (token1 per token0) to the nearest
// lower tick, unclamped and unsnapped.
func V4PriceToTick(price float64, decimals0, decimals1 uint8) int32 {
	raw := price / math.Pow(10, float64(int(decimals0)-int(decimals1)))
	return int32(math.Floor(math.Log(raw) / math.Log(1.0001)))
}

// SnapTickDown / SnapTickUp round a tick to a multiple of spacing, clamped
// to the usable range.
func SnapTickDown(tick, spacing int32) int32 {
	t := tick / spacing * spacing
	if tick < 0 && tick%spacing != 0 {
		t -= spacing
	}
	return clampTick(t, spacing)
}

func SnapTickUp(tick, spacing int32) int32 {
	t := tick / spacing * spacing
	if tick > 0 && tick%spacing != 0 {
		t += spacing
	}
	return clampTick(t, spacing)
}

func clampTick(t, spacing int32) int32 {
	if lo := V4MinUsableTick(spacing); t < lo {
		return lo
	}
	if hi := V4MaxUsableTick(spacing); t > hi {
		return hi
	}
	return t
}

// V4PercentRangeTicks returns the (lower, upper) ticks for a ±pct range
// around currentTick, snapped outward to spacing ("or close" to ±pct).
func V4PercentRangeTicks(currentTick int32, pct float64, spacing int32) (int32, int32) {
	down := int32(math.Floor(math.Log(1-pct) / math.Log(1.0001)))
	up := int32(math.Ceil(math.Log(1+pct) / math.Log(1.0001)))
	lower := SnapTickDown(currentTick+down, spacing)
	upper := SnapTickUp(currentTick+up, spacing)
	if upper <= lower {
		upper = lower + spacing
	}
	return lower, upper
}

// SqrtPriceX96FromPrice converts a human price (token1 per token0) to a
// Q64.96 sqrt price for initializePool.
func SqrtPriceX96FromPrice(price float64, decimals0, decimals1 uint8) *big.Int {
	raw := price / math.Pow(10, float64(int(decimals0)-int(decimals1)))
	s := new(big.Float).SetPrec(256).SetFloat64(math.Sqrt(raw))
	s.Mul(s, new(big.Float).SetInt(q96))
	out, _ := s.Int(nil)
	return out
}

func sortSqrt(a, b *big.Int) (*big.Int, *big.Int) {
	if a.Cmp(b) > 0 {
		return b, a
	}
	return a, b
}

func mulDiv(a, b, d *big.Int, roundUp bool) *big.Int {
	n := new(big.Int).Mul(a, b)
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	if roundUp && r.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	return q
}

// LiquidityForAmount0 / LiquidityForAmount1 / LiquidityForAmounts port
// LiquidityAmounts.sol.
func LiquidityForAmount0(sqrtA, sqrtB, amount0 *big.Int) *big.Int {
	sqrtA, sqrtB = sortSqrt(sqrtA, sqrtB)
	intermediate := mulDiv(sqrtA, sqrtB, q96, false)
	return mulDiv(amount0, intermediate, new(big.Int).Sub(sqrtB, sqrtA), false)
}

func LiquidityForAmount1(sqrtA, sqrtB, amount1 *big.Int) *big.Int {
	sqrtA, sqrtB = sortSqrt(sqrtA, sqrtB)
	return mulDiv(amount1, q96, new(big.Int).Sub(sqrtB, sqrtA), false)
}

func LiquidityForAmounts(sqrtP, sqrtA, sqrtB, amount0, amount1 *big.Int) *big.Int {
	sqrtA, sqrtB = sortSqrt(sqrtA, sqrtB)
	switch {
	case sqrtP.Cmp(sqrtA) <= 0:
		return LiquidityForAmount0(sqrtA, sqrtB, amount0)
	case sqrtP.Cmp(sqrtB) < 0:
		l0 := LiquidityForAmount0(sqrtP, sqrtB, amount0)
		l1 := LiquidityForAmount1(sqrtA, sqrtP, amount1)
		if l0.Cmp(l1) < 0 {
			return l0
		}
		return l1
	default:
		return LiquidityForAmount1(sqrtA, sqrtB, amount1)
	}
}

// AmountsForLiquidity returns the token amounts (rounded up, as the pool
// charges them) needed to mint liquidity in [sqrtA, sqrtB] at price sqrtP.
func AmountsForLiquidity(sqrtP, sqrtA, sqrtB, liquidity *big.Int) (amount0, amount1 *big.Int) {
	sqrtA, sqrtB = sortSqrt(sqrtA, sqrtB)
	amount0, amount1 = big.NewInt(0), big.NewInt(0)
	lo, hi := sqrtA, sqrtB
	if sqrtP.Cmp(sqrtA) > 0 {
		lo = sqrtP
	}
	if sqrtP.Cmp(sqrtB) < 0 {
		hi = sqrtP
	}
	if lo.Cmp(sqrtB) < 0 {
		// amount0 = L·Q96·(sqrtB−lo) / sqrtB / lo, rounded up
		num := new(big.Int).Lsh(liquidity, 96)
		a := mulDiv(num, new(big.Int).Sub(sqrtB, lo), sqrtB, true)
		amount0 = mulDiv(a, big.NewInt(1), lo, true)
	}
	if hi.Cmp(sqrtA) > 0 {
		amount1 = mulDiv(liquidity, new(big.Int).Sub(hi, sqrtA), q96, true)
	}
	return amount0, amount1
}

// ---- PositionManager calldata ----

const v4PositionManagerMintABI = `[
 {"type":"function","name":"initializePool","inputs":[{"name":"key","type":"tuple","components":[{"name":"currency0","type":"address"},{"name":"currency1","type":"address"},{"name":"fee","type":"uint24"},{"name":"tickSpacing","type":"int24"},{"name":"hooks","type":"address"}]},{"name":"sqrtPriceX96","type":"uint160"}],"outputs":[{"type":"int24"}]},
 {"type":"function","name":"modifyLiquidities","inputs":[{"name":"unlockData","type":"bytes"},{"name":"deadline","type":"uint256"}],"outputs":[]},
 {"type":"function","name":"multicall","inputs":[{"name":"data","type":"bytes[]"}],"outputs":[{"type":"bytes[]"}]}
]`

type v4PoolKeyABI struct {
	Currency0   common.Address
	Currency1   common.Address
	Fee         *big.Int
	TickSpacing *big.Int
	Hooks       common.Address
}

func (k V4PoolKey) abiTuple() v4PoolKeyABI {
	return v4PoolKeyABI{k.Currency0, k.Currency1, big.NewInt(int64(k.Fee)), big.NewInt(int64(k.TickSpacing)), k.Hooks}
}

func mustType(t string, comps []abi.ArgumentMarshaling) abi.Type {
	ty, err := abi.NewType(t, "", comps)
	if err != nil {
		panic(err)
	}
	return ty
}

var (
	v4PosMgrABI = func() abi.ABI {
		a, err := abi.JSON(strings.NewReader(v4PositionManagerMintABI))
		if err != nil {
			panic(err)
		}
		return a
	}()
	poolKeyComps = []abi.ArgumentMarshaling{
		{Name: "currency0", Type: "address"}, {Name: "currency1", Type: "address"},
		{Name: "fee", Type: "uint24"}, {Name: "tickSpacing", Type: "int24"}, {Name: "hooks", Type: "address"},
	}
	mintParamsArgs = abi.Arguments{
		{Type: mustType("tuple", poolKeyComps)},
		{Type: mustType("int24", nil)}, {Type: mustType("int24", nil)},
		{Type: mustType("uint256", nil)},
		{Type: mustType("uint128", nil)}, {Type: mustType("uint128", nil)},
		{Type: mustType("address", nil)},
		{Type: mustType("bytes", nil)},
	}
	twoAddrArgs = abi.Arguments{{Type: mustType("address", nil)}, {Type: mustType("address", nil)}}
	burnArgs    = abi.Arguments{
		{Type: mustType("uint256", nil)},
		{Type: mustType("uint128", nil)}, {Type: mustType("uint128", nil)},
		{Type: mustType("bytes", nil)},
	}
	threeAddrArgs = abi.Arguments{{Type: mustType("address", nil)}, {Type: mustType("address", nil)}, {Type: mustType("address", nil)}}
	unlockArgs    = abi.Arguments{{Type: mustType("bytes", nil)}, {Type: mustType("bytes[]", nil)}}
)

// V4MintParams describes one MINT_POSITION on the PositionManager.
type V4MintParams struct {
	Key              V4PoolKey
	TickLower        int32
	TickUpper        int32
	Liquidity        *big.Int
	Amount0Max       *big.Int
	Amount1Max       *big.Int
	Owner            common.Address
	InitSqrtPriceX96 *big.Int // non-nil → prepend initializePool (pool doesn't exist yet)
	PermitCalldata   []byte   // non-nil → PositionManager.permit/permitBatch runs first
}

// BuildV4MintCalldata builds PositionManager.multicall([initializePool?,
// modifyLiquidities(MINT_POSITION, SETTLE_PAIR, SWEEP?)]). SWEEP of
// currency0 back to the owner is added when currency0 is native ETH, so any
// unspent msg.value is refunded.
func BuildV4MintCalldata(p V4MintParams, deadline *big.Int) ([]byte, error) {
	mint, err := mintParamsArgs.Pack(p.Key.abiTuple(), big.NewInt(int64(p.TickLower)), big.NewInt(int64(p.TickUpper)),
		p.Liquidity, p.Amount0Max, p.Amount1Max, p.Owner, []byte{})
	if err != nil {
		return nil, fmt.Errorf("pack mint params: %w", err)
	}
	settle, err := twoAddrArgs.Pack(p.Key.Currency0, p.Key.Currency1)
	if err != nil {
		return nil, fmt.Errorf("pack settle params: %w", err)
	}
	actions := []byte{v4ActionMintPosition, v4ActionSettlePair}
	params := [][]byte{mint, settle}
	if p.Key.Currency0 == (common.Address{}) {
		sweep, err := twoAddrArgs.Pack(p.Key.Currency0, p.Owner)
		if err != nil {
			return nil, fmt.Errorf("pack sweep params: %w", err)
		}
		actions = append(actions, v4ActionSweep)
		params = append(params, sweep)
	}
	unlock, err := unlockArgs.Pack(actions, params)
	if err != nil {
		return nil, fmt.Errorf("pack unlock data: %w", err)
	}
	modify, err := v4PosMgrABI.Pack("modifyLiquidities", unlock, deadline)
	if err != nil {
		return nil, fmt.Errorf("pack modifyLiquidities: %w", err)
	}
	calls := [][]byte{}
	if p.PermitCalldata != nil {
		calls = append(calls, p.PermitCalldata)
	}
	if p.InitSqrtPriceX96 != nil {
		init, err := v4PosMgrABI.Pack("initializePool", p.Key.abiTuple(), p.InitSqrtPriceX96)
		if err != nil {
			return nil, fmt.Errorf("pack initializePool: %w", err)
		}
		calls = append(calls, init)
	}
	calls = append(calls, modify)
	return v4PosMgrABI.Pack("multicall", calls)
}

// BuildV4BurnCalldata builds PositionManager.modifyLiquidities(BURN_POSITION,
// TAKE_PAIR): removes all of tokenID's liquidity plus its fees, burns the NFT,
// and pays both currencies to recipient. The mins apply to the principal only
// (PositionManager._burn checks liquidityDelta minus fees).
func BuildV4BurnCalldata(tokenID, amount0Min, amount1Min *big.Int, key V4PoolKey, recipient common.Address, deadline *big.Int) ([]byte, error) {
	burn, err := burnArgs.Pack(tokenID, amount0Min, amount1Min, []byte{})
	if err != nil {
		return nil, fmt.Errorf("pack burn params: %w", err)
	}
	take, err := threeAddrArgs.Pack(key.Currency0, key.Currency1, recipient)
	if err != nil {
		return nil, fmt.Errorf("pack take params: %w", err)
	}
	unlock, err := unlockArgs.Pack([]byte{v4ActionBurnPosition, v4ActionTakePair}, [][]byte{burn, take})
	if err != nil {
		return nil, fmt.Errorf("pack unlock data: %w", err)
	}
	return v4PosMgrABI.Pack("modifyLiquidities", unlock, deadline)
}

// V4PoolState is the on-chain state the Create Pool screen needs for one key.
type V4PoolState struct {
	PoolID       common.Hash
	Exists       bool
	SqrtPriceX96 *big.Int
	Tick         int32
	ProtocolFee  uint32
	Liquidity    *big.Int
}

// CheckV4Pool reads StateView.getSlot0 for key: a fully-specified key whose
// sqrtPriceX96 is non-zero has been initialized.
func CheckV4Pool(rpcURL string, key V4PoolKey) (V4PoolState, error) {
	id := ComputePoolId(key.Currency0, key.Currency1, key.Hooks, key.Fee, key.TickSpacing)
	st := V4PoolState{PoolID: id}
	info, err := FetchPoolInfo(rpcURL, id)
	if err != nil {
		return st, err
	}
	sp, ok := new(big.Int).SetString(info.SqrtPriceX96, 10)
	if !ok {
		return st, fmt.Errorf("bad sqrtPriceX96 %q", info.SqrtPriceX96)
	}
	st.SqrtPriceX96 = sp
	st.Exists = sp.Sign() != 0
	st.Tick = int32(info.Tick)
	st.ProtocolFee = info.ProtocolFee
	if l, ok := new(big.Int).SetString(info.Liquidity, 10); ok {
		st.Liquidity = l
	}
	return st, nil
}

// V4ReferencePrice suggests a starting price (token1 per token0, human
// units) for a pool that doesn't exist yet, taken from whichever existing
// pool of the same pair has the most active liquidity: the other V4 fee
// tiers (no hooks) and the V3 pools (native ETH looked up as WETH). A thin
// or stale pool can sit far from the market, so the deepest one wins rather
// than the first found. Returns ok=false when none has a price.
func V4ReferencePrice(ctx context.Context, rpcURL string, key V4PoolKey, decimals0, decimals1 uint8) (price float64, source string, ok bool) {
	client, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		return 0, "", false
	}
	defer client.Close()
	addrs := addressesForClient(ctx, client)
	best := big.NewInt(0)
	consider := func(liq *big.Int, p float64, src string) {
		if liq != nil && liq.Cmp(best) > 0 && p > 0 {
			best, price, source, ok = liq, p, src, true
		}
	}
	if parsedABI, err := abi.JSON(strings.NewReader(poolManagerViewABI)); err == nil {
		for _, t := range V4FeeTiers {
			if t.Fee == key.Fee && key.Hooks == (common.Address{}) {
				continue
			}
			id := ComputePoolId(key.Currency0, key.Currency1, common.Address{}, t.Fee, t.TickSpacing)
			sp, _, _, _, liq, err := v4GetSlot0(ctx, client, &parsedABI, addrs.V4StateView, id)
			if err == nil && sp.Sign() != 0 {
				consider(liq, SqrtPriceX96ToPrice(sp, decimals0, decimals1), "V4 "+t.Label+" pool")
			}
		}
	}
	if addrs.FactoryV3 == (common.Address{}) {
		return price, source, ok
	}
	a0, a1 := key.Currency0, key.Currency1
	if a0 == (common.Address{}) {
		a0 = addrs.WETH
	}
	for _, fee := range []uint32{100, 500, 3000, 10000} {
		pool, err := v3FactoryGetPool(ctx, client, addrs.FactoryV3, a0, a1, fee)
		if err != nil || pool == (common.Address{}) {
			continue
		}
		sp, err := v3ReadSqrtPriceX96(ctx, client, pool)
		if err != nil || sp.Sign() == 0 {
			continue
		}
		liq, err := v3PoolLiquidity(ctx, client, pool)
		if err != nil {
			continue
		}
		src := fmt.Sprintf("V3 %.2f%% pool", float64(fee)/10000)
		// V3 orders by address; WETH may sort after the other token.
		if bytes.Compare(a0.Bytes(), a1.Bytes()) < 0 {
			consider(liq, SqrtPriceX96ToPrice(sp, decimals0, decimals1), src)
		} else if inv := SqrtPriceX96ToPrice(sp, decimals1, decimals0); inv > 0 {
			consider(liq, 1/inv, src)
		}
	}
	return price, source, ok
}
