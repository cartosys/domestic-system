package main

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"charm-wallet-tui/config"
	"charm-wallet-tui/helpers"
	"charm-wallet-tui/rpc"
	"charm-wallet-tui/store"
	"charm-wallet-tui/styles"
	"charm-wallet-tui/views/uniswap"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// buildTokenList builds the list of swappable tokens from wallet details and watchlist.
func (m model) buildTokenList() []uniswap.TokenOption {
	type heldToken struct {
		balance  *big.Int
		decimals uint8
	}
	held := make(map[string]heldToken, len(m.details.Tokens))
	for _, token := range m.details.Tokens {
		held[token.Symbol] = heldToken{balance: token.Balance, decimals: token.Decimals}
	}

	tokens := []uniswap.TokenOption{{
		Symbol:   "ETH",
		Balance:  m.details.EthWei,
		Decimals: 18,
		IsETH:    true,
	}}

	for _, wt := range m.tokenWatchForActiveChain() {
		opt := uniswap.TokenOption{
			Symbol:   wt.Symbol,
			Decimals: wt.Decimals,
			IsETH:    false,
			Address:  wt.Address,
		}
		if h, ok := held[wt.Symbol]; ok {
			opt.Balance = h.balance
			opt.Decimals = h.decimals
		}
		tokens = append(tokens, opt)
	}
	return tokens
}

// chainID returns the connected chain's ID, or nil if there is no connection
// or the lookup failed at connect time. helpers.UniswapAddressesForChain treats
// nil as "assume mainnet", matching the app's existing default network.
func (m *model) chainID() *big.Int {
	if m.ethClient == nil {
		return nil
	}
	return m.ethClient.DetectedChainID
}

// v4PositionCacheKey is owner's key in v4PositionCache ("" when the chain is unknown).
func (m *model) v4PositionCacheKey(owner common.Address) string {
	cid := m.chainID()
	if cid == nil {
		return ""
	}
	key := cid.String() + ":" + strings.ToLower(owner.Hex())
	if ep := m.localEndpoint(); ep != "" {
		return localPositionKeyPrefix + ep + "|" + key
	}
	return key
}

// localPositionKeyPrefix marks v4PositionCache keys of fork/dev nodes. They
// live in memory only (see saveConfig): their token IDs and scanned ranges are
// meaningless once the node stops.
const localPositionKeyPrefix = "local|"

// v4PositionCacheEntry returns key's entry. A fork starts from the entry saved
// for the public chain it inherited its positions from.
func (m *model) v4PositionCacheEntry(key string) config.V4PositionCache {
	e, ok := m.v4PositionCache[key]
	if !ok && strings.HasPrefix(key, localPositionKeyPrefix) {
		e = m.v4PositionCache[key[strings.LastIndex(key, "|")+1:]]
		e.TokenIDs = slices.Clone(e.TokenIDs)
	}
	return e
}

// dropLocalPositionCache forgets every fork/dev entry; the node may have restarted.
func (m *model) dropLocalPositionCache() {
	for k := range m.v4PositionCache {
		if strings.HasPrefix(k, localPositionKeyPrefix) {
			delete(m.v4PositionCache, k)
		}
	}
}

// fetchActiveLiquidityPositions loads the active wallet's V4 positions, seeded by its cache entry.
func (m *model) fetchActiveLiquidityPositions() tea.Cmd {
	owner := common.HexToAddress(m.activeAddress)
	key := m.v4PositionCacheKey(owner)
	return fetchLiquidityPositions(m.rpcURL, owner, key, m.v4PositionCacheEntry(key))
}

// isOwnWallet reports whether addr is one of the configured wallets.
func (m *model) isOwnWallet(addr common.Address) bool {
	for _, w := range m.accounts {
		if common.HexToAddress(w.Address) == addr {
			return true
		}
	}
	return false
}

// applyV4PositionTransfers updates v4PositionCache from a confirmed receipt's
// PositionManager Transfer events: a mint to a cached wallet adds the token ID,
// a transfer or burn away from one removes it. Reports whether anything changed.
func (m *model) applyV4PositionTransfers(logs []*types.Log) bool {
	posMgr := helpers.UniswapAddressesForChain(m.chainID()).V4PositionManager
	changed := false
	for _, t := range helpers.V4PositionTransfers(logs, posMgr) {
		id := t.TokenID.String()
		if key := m.v4PositionCacheKey(t.From); key != "" {
			if e, ok := m.v4PositionCache[key]; ok {
				for i, s := range e.TokenIDs {
					if s == id {
						e.TokenIDs = append(e.TokenIDs[:i:i], e.TokenIDs[i+1:]...)
						m.v4PositionCache[key] = e
						m.logInfo(fmt.Sprintf("Removed V4 position #%s from local cache", id))
						changed = true
						break
					}
				}
			}
		}
		if (t.From == common.Address{}) && m.isOwnWallet(t.To) {
			if key := m.v4PositionCacheKey(t.To); key != "" {
				if m.v4PositionCache == nil {
					m.v4PositionCache = map[string]config.V4PositionCache{}
				}
				e := m.v4PositionCacheEntry(key)
				if !slices.Contains(e.TokenIDs, id) {
					e.TokenIDs = append(e.TokenIDs, id)
					m.v4PositionCache[key] = e
					m.logInfo(fmt.Sprintf("Added minted V4 position #%s to local cache", id))
					changed = true
				}
			}
		}
	}
	return changed
}

// tokenWatchForActiveChain returns m.tokenWatch filtered to the connected
// chain, so balance loads, the tx indexer, the Watched Tokens page, and the
// Uniswap token picker only ever see the current network's addresses.
func (m *model) tokenWatchForActiveChain() []rpc.WatchedToken {
	return tokensForChain(m.tokenWatch, m.chainID())
}

// pairResolution carries routing metadata for a resolved token pair.
type pairResolution struct {
	pairAddr   common.Address // V2 pair contract or V3 pool contract; zero for V4
	tokenIn    common.Address
	version    helpers.PoolVersion
	v3Fee      uint32
	v3TokenOut common.Address // explicit tokenOut needed by QuoterV2
	v4Key      helpers.V4PoolKey
	v4PoolID   common.Hash
}

// pairCacheEntry caches the result of an on-chain factory lookup for a token
// pair (direction-agnostic — tokenIn/v3TokenOut are filled in fresh by
// resolvePairCached for whichever direction is currently selected).
type pairCacheEntry struct {
	resolution pairResolution
	ok         bool
}

// poolPref is the Swap screen's Uniswap version choice, cycled with v.
type poolPref uint8

const (
	poolPrefAuto poolPref = iota // V3, then V2, then V4 (ResolvePairOnChain's order)
	poolPrefV2
	poolPrefV3
	poolPrefV4
)

func (p poolPref) version() helpers.PoolVersion {
	return [...]helpers.PoolVersion{0, helpers.PoolVersionV2, helpers.PoolVersionV3, helpers.PoolVersionV4}[p]
}

func (p poolPref) label() string {
	if p == poolPrefAuto {
		return "auto"
	}
	return strings.ToLower(p.version().String())
}

// noPoolError is the quote error shown when the pair has no pool for pref.
func noPoolError(pref poolPref, from, to string) string {
	v := "V2/V3/V4"
	if pref != poolPrefAuto {
		v = pref.version().String()
	}
	return fmt.Sprintf("No Uniswap %s pool found for %s/%s", v, from, to)
}

// v4KeyMismatch reports when a V4 pool's currencies don't match the selected
// tokens as V4 sees them (ETH is 0x0): pair lookups use WETH for both ETH and
// WETH, so a native-ETH pool can resolve for a WETH selection and vice versa.
func v4KeyMismatch(pr pairResolution, from, to uniswap.TokenOption) string {
	if pr.version != helpers.PoolVersionV4 {
		return ""
	}
	k := pr.v4Key
	for _, t := range []uniswap.TokenOption{from, to} {
		if c := v4CurrencyForToken(t); c != k.Currency0 && c != k.Currency1 {
			if t.IsETH {
				return "This V4 pool uses WETH, not native ETH: pick WETH"
			}
			return "This V4 pool uses native ETH, not WETH: pick ETH"
		}
	}
	return ""
}

// swapRouteInfo describes the pool the current quote came from, e.g.
// "via Uniswap V4 · 0.30%"; empty while there is no quote.
func (m model) swapRouteInfo() string {
	if m.uniswapQuote == nil {
		return ""
	}
	switch m.uniswapLastVersion {
	case helpers.PoolVersionV3:
		return fmt.Sprintf("via Uniswap V3 · %.2f%%", float64(m.uniswapLastFee)/10000)
	case helpers.PoolVersionV4:
		s := fmt.Sprintf("via Uniswap V4 · %.2f%%", float64(m.uniswapLastV4Key.Fee)/10000)
		if m.uniswapLastV4Key.Hooks != (common.Address{}) {
			s += " · hook pool"
		}
		return s
	}
	return "via Uniswap V2 · 0.30%"
}

// tokenAddrForLookup returns the ERC-20 address to use when querying
// factories/pools for opt — native ETH has no contract, so WETH stands in,
// matching how the router/quoter calls already treat ETH elsewhere.
func tokenAddrForLookup(opt uniswap.TokenOption, weth common.Address) common.Address {
	if opt.IsETH {
		return weth
	}
	return opt.Address
}

// pairCacheKey normalizes two token addresses into an order-independent key,
// since a pool is the same regardless of swap direction.
func pairCacheKey(a, b common.Address) string {
	ah, bh := strings.ToLower(a.Hex()), strings.ToLower(b.Hex())
	if ah > bh {
		ah, bh = bh, ah
	}
	return ah + "_" + bh
}

// resolvePairCached returns a cached pair resolution without any on-chain
// I/O. found=false means this pair has never been looked up this session
// (the caller should dispatch resolvePairOnChain). found=true with ok=false
// means it was already looked up and definitively has no tradable pool.
func (m *model) resolvePairCached(from, to uniswap.TokenOption) (res pairResolution, ok bool, found bool) {
	addrs := helpers.UniswapAddressesForChain(m.chainID())
	tokenInAddr := tokenAddrForLookup(from, addrs.WETH)
	tokenOutAddr := tokenAddrForLookup(to, addrs.WETH)

	entry, found := m.pairCache[pairCacheKey(tokenInAddr, tokenOutAddr)+"_"+m.uniswapPoolPref.label()]
	if !found {
		return pairResolution{}, false, false
	}
	if !entry.ok {
		return pairResolution{}, false, true
	}
	res = entry.resolution
	res.tokenIn = tokenInAddr
	if res.version == helpers.PoolVersionV3 {
		res.v3TokenOut = tokenOutAddr
	}
	return res, true, true
}

// resolvePairOnChain dispatches an on-chain Uniswap V2/V3 factory lookup for
// tokenA/tokenB. fromIdx/toIdx capture the dropdown selection active when the
// lookup was dispatched, so handlePairLookupResult can detect a stale result
// if the user changes the selection before the lookup returns.
func resolvePairOnChain(client *rpc.Client, addrs helpers.UniswapNetworkAddresses, tokenA, tokenB common.Address, fromIdx, toIdx int, reverse bool, pref poolPref) tea.Cmd {
	return func() tea.Msg {
		key := pairCacheKey(tokenA, tokenB) + "_" + pref.label()
		if client == nil || client.Client == nil {
			return pairLookupResultMsg{cacheKey: key, fromIdx: fromIdx, toIdx: toIdx, reverse: reverse, ok: false}
		}
		// 20s (not the 10s V2/V3 factory calls use) to give the V4 tier's
		// bounded recent-block log scan (resolveV4Pool) the same budget
		// FetchPoolKey already uses for an equivalent scan; this only
		// affects lookups that fall through past V2/V3.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var pool helpers.ResolvedPool
		var err error
		if pref == poolPrefAuto {
			pool, err = helpers.ResolvePairOnChain(ctx, client.Client, addrs, tokenA, tokenB)
		} else {
			pool, err = helpers.ResolvePairVersion(ctx, client.Client, addrs, tokenA, tokenB, pref.version())
		}
		if err != nil {
			return pairLookupResultMsg{cacheKey: key, fromIdx: fromIdx, toIdx: toIdx, reverse: reverse, ok: false}
		}
		return pairLookupResultMsg{
			cacheKey: key, fromIdx: fromIdx, toIdx: toIdx, reverse: reverse, ok: true,
			resolution: pairResolution{
				pairAddr: pool.PairAddr, version: pool.Version, v3Fee: pool.V3Fee,
				v4Key: pool.V4Key, v4PoolID: pool.V4PoolID,
			},
		}
	}
}

// handlePairLookupResult applies the result of an on-chain factory lookup
// dispatched by resolvePairOnChain: caches it, then resumes whichever quote
// direction triggered the lookup. If the from/to selection has changed since
// the lookup was dispatched, the result is still cached (not wasted) but no
// quote is resumed for it.
func (m *model) handlePairLookupResult(msg pairLookupResultMsg) (tea.Model, tea.Cmd) {
	m.uniswapResolvingPair = false
	m.pairCache[msg.cacheKey] = pairCacheEntry{resolution: msg.resolution, ok: msg.ok}

	if msg.fromIdx != m.uniswapFromTokenIdx || msg.toIdx != m.uniswapToTokenIdx {
		return m, nil
	}
	if !msg.ok {
		if fromToken, toToken, ok := m.resolveSwapTokens(); ok {
			m.uniswapQuoteError = noPoolError(m.uniswapPoolPref, fromToken.Symbol, toToken.Symbol)
			m.logWarn(m.uniswapQuoteError)
		}
		return m, nil
	}
	if msg.reverse {
		return m, m.maybeRequestReverseUniswapQuote()
	}
	return m, m.maybeRequestUniswapQuote()
}

// resolveSwapTokens returns the from/to TokenOptions and whether the pair is valid.
func (m *model) resolveSwapTokens() (from, to uniswap.TokenOption, ok bool) {
	tokens := m.buildTokenList()
	if m.uniswapFromTokenIdx < 0 || m.uniswapFromTokenIdx >= len(tokens) {
		return
	}
	if m.uniswapToTokenIdx < 0 || m.uniswapToTokenIdx >= len(tokens) {
		return
	}
	from = tokens[m.uniswapFromTokenIdx]
	to = tokens[m.uniswapToTokenIdx]
	ok = from.Symbol != to.Symbol
	return
}

// clearQuoteState resets all swap quote fields.
func (m *model) clearQuoteState() {
	m.uniswapQuote = nil
	m.uniswapQuoteError = ""
	m.uniswapPriceImpactWarn = ""
	m.uniswapHookWarn = ""
}

// maybeRequestUniswapQuote triggers a forward swap quote fetch (input → output).
func (m *model) maybeRequestUniswapQuote() tea.Cmd {
	if m.uniswapFromAmount == "" || m.uniswapFromAmount == "0" {
		m.uniswapToAmount = ""
		m.clearQuoteState()
		m.lastQuoteFromAmount = ""
		return nil
	}

	fromToken, toToken, ok := m.resolveSwapTokens()
	if !ok {
		return nil
	}

	if m.lastQuoteFromAmount == m.uniswapFromAmount &&
		m.lastQuoteFromTokenIdx == m.uniswapFromTokenIdx &&
		m.lastQuoteToTokenIdx == m.uniswapToTokenIdx &&
		m.uniswapQuote != nil && m.uniswapToAmount != "" {
		return nil
	}

	amountFloat := new(big.Float)
	if _, ok := amountFloat.SetString(m.uniswapFromAmount); !ok {
		return nil
	}
	multiplier := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(fromToken.Decimals)), nil))
	amountIn, _ := new(big.Float).Mul(amountFloat, multiplier).Int(nil)
	if amountIn == nil || amountIn.Sign() <= 0 {
		return nil
	}

	pr, ok, found := m.resolvePairCached(fromToken, toToken)
	if !found {
		addrs := helpers.UniswapAddressesForChain(m.chainID())
		tokenA := tokenAddrForLookup(fromToken, addrs.WETH)
		tokenB := tokenAddrForLookup(toToken, addrs.WETH)
		m.uniswapResolvingPair = true
		m.clearQuoteState()
		return resolvePairOnChain(m.ethClient, addrs, tokenA, tokenB, m.uniswapFromTokenIdx, m.uniswapToTokenIdx, false, m.uniswapPoolPref)
	}
	if !ok {
		m.uniswapQuoteError = noPoolError(m.uniswapPoolPref, fromToken.Symbol, toToken.Symbol)
		return nil
	}

	m.lastQuoteFromAmount = m.uniswapFromAmount
	m.lastQuoteFromTokenIdx = m.uniswapFromTokenIdx
	m.lastQuoteToTokenIdx = m.uniswapToTokenIdx
	m.uniswapToAmount = ""
	m.clearQuoteState()
	m.uniswapEstimating = true

	if msg := v4KeyMismatch(pr, fromToken, toToken); msg != "" {
		m.uniswapQuoteError = msg
		m.uniswapEstimating = false
		return nil
	}
	m.uniswapLastVersion = pr.version
	switch pr.version {
	case helpers.PoolVersionV3:
		m.uniswapLastFee = pr.v3Fee
		addrs := helpers.UniswapAddressesForChain(m.chainID())
		return fetchV3SwapQuote(m.ethClient, addrs.QuoterV2, pr.pairAddr, pr.tokenIn, pr.v3TokenOut, pr.v3Fee, amountIn)
	case helpers.PoolVersionV4:
		m.uniswapLastV4Key = pr.v4Key
		m.uniswapLastV4PoolID = pr.v4PoolID
		addrs := helpers.UniswapAddressesForChain(m.chainID())
		return fetchV4SwapQuote(m.ethClient, addrs, pr.v4Key, pr.v4PoolID, v4CurrencyForToken(fromToken), amountIn)
	default:
		m.uniswapLastFee = 0
		return fetchUniswapQuote(m.ethClient, pr.pairAddr, pr.tokenIn, amountIn)
	}
}

// maybeRequestReverseUniswapQuote triggers a reverse swap quote fetch (output → required input).
func (m *model) maybeRequestReverseUniswapQuote() tea.Cmd {
	if m.uniswapToAmount == "" || m.uniswapToAmount == "0" {
		m.uniswapFromAmount = ""
		m.clearQuoteState()
		return nil
	}

	fromToken, toToken, ok := m.resolveSwapTokens()
	if !ok {
		return nil
	}

	if m.lastQuoteToAmount == m.uniswapToAmount &&
		m.lastQuoteFromTokenIdx == m.uniswapFromTokenIdx &&
		m.lastQuoteToTokenIdx == m.uniswapToTokenIdx &&
		m.uniswapQuote != nil && m.uniswapFromAmount != "" {
		return nil
	}

	amountOutFloat := new(big.Float)
	if _, ok := amountOutFloat.SetString(m.uniswapToAmount); !ok {
		return nil
	}
	multiplier := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(toToken.Decimals)), nil))
	amountOut, _ := new(big.Float).Mul(amountOutFloat, multiplier).Int(nil)
	if amountOut == nil || amountOut.Sign() <= 0 {
		return nil
	}

	pr, ok, found := m.resolvePairCached(fromToken, toToken)
	if !found {
		addrs := helpers.UniswapAddressesForChain(m.chainID())
		tokenA := tokenAddrForLookup(fromToken, addrs.WETH)
		tokenB := tokenAddrForLookup(toToken, addrs.WETH)
		m.uniswapResolvingPair = true
		m.clearQuoteState()
		return resolvePairOnChain(m.ethClient, addrs, tokenA, tokenB, m.uniswapFromTokenIdx, m.uniswapToTokenIdx, true, m.uniswapPoolPref)
	}
	if !ok {
		m.uniswapQuoteError = noPoolError(m.uniswapPoolPref, fromToken.Symbol, toToken.Symbol)
		return nil
	}

	m.lastQuoteToAmount = m.uniswapToAmount
	m.lastQuoteFromTokenIdx = m.uniswapFromTokenIdx
	m.lastQuoteToTokenIdx = m.uniswapToTokenIdx
	m.uniswapFromAmount = ""
	m.clearQuoteState()
	m.uniswapEstimating = true
	m.logInfo(fmt.Sprintf("Calculating required input for %s %s", m.uniswapToAmount, toToken.Symbol))

	if msg := v4KeyMismatch(pr, fromToken, toToken); msg != "" {
		m.uniswapQuoteError = msg
		m.uniswapEstimating = false
		return nil
	}
	m.uniswapLastVersion = pr.version
	switch pr.version {
	case helpers.PoolVersionV3:
		m.uniswapLastFee = pr.v3Fee
		addrs := helpers.UniswapAddressesForChain(m.chainID())
		return fetchV3ReverseSwapQuote(m.ethClient, addrs.QuoterV2, pr.pairAddr, pr.tokenIn, pr.v3TokenOut, pr.v3Fee, amountOut)
	case helpers.PoolVersionV4:
		m.uniswapLastV4Key = pr.v4Key
		m.uniswapLastV4PoolID = pr.v4PoolID
		addrs := helpers.UniswapAddressesForChain(m.chainID())
		return fetchV4ReverseSwapQuote(m.ethClient, addrs, pr.v4Key, pr.v4PoolID, v4CurrencyForToken(fromToken), amountOut)
	default:
		m.uniswapLastFee = 0
		return fetchReverseUniswapQuote(m.ethClient, pr.pairAddr, pr.tokenIn, amountOut, fromToken.Decimals)
	}
}

// fetchUniswapQuote fetches a forward swap quote from Uniswap V2.
func fetchUniswapQuote(client *rpc.Client, pairAddr, tokenInAddr common.Address, amountIn *big.Int) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return uniswapQuoteMsg{nil, fmt.Errorf("no RPC client")}
		}
		quote, err := helpers.GetSwapQuote(client.Client, pairAddr, tokenInAddr, amountIn)
		return uniswapQuoteMsg{quote, err}
	}
}

// fetchReverseUniswapQuote calculates the required input amount for a desired output amount.
func fetchReverseUniswapQuote(client *rpc.Client, pairAddr, tokenInAddr common.Address, amountOut *big.Int, _ uint8) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return uniswapQuoteMsg{nil, fmt.Errorf("no RPC client")}
		}
		quote, err := helpers.GetReverseSwapQuote(client.Client, pairAddr, tokenInAddr, amountOut)
		return uniswapQuoteMsg{quote, err}
	}
}

// fetchV3SwapQuote fetches an exact-input quote from the Uniswap V3 QuoterV2.
func fetchV3SwapQuote(client *rpc.Client, quoterV2, poolAddr, tokenIn, tokenOut common.Address, fee uint32, amountIn *big.Int) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return uniswapQuoteMsg{nil, fmt.Errorf("no RPC client")}
		}
		quote, err := helpers.GetV3SwapQuote(client.Client, quoterV2, poolAddr, tokenIn, tokenOut, fee, amountIn)
		return uniswapQuoteMsg{quote, err}
	}
}

// fetchV3ReverseSwapQuote fetches an exact-output quote from the Uniswap V3 QuoterV2.
func fetchV3ReverseSwapQuote(client *rpc.Client, quoterV2, poolAddr, tokenIn, tokenOut common.Address, fee uint32, amountOut *big.Int) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return uniswapQuoteMsg{nil, fmt.Errorf("no RPC client")}
		}
		quote, err := helpers.GetV3ReverseSwapQuote(client.Client, quoterV2, poolAddr, tokenIn, tokenOut, fee, amountOut)
		return uniswapQuoteMsg{quote, err}
	}
}

// fetchV4SwapQuote fetches an exact-input quote from the Uniswap V4Quoter.
func fetchV4SwapQuote(client *rpc.Client, addrs helpers.UniswapNetworkAddresses, key helpers.V4PoolKey, poolID common.Hash, tokenIn common.Address, amountIn *big.Int) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return uniswapQuoteMsg{nil, fmt.Errorf("no RPC client")}
		}
		quote, err := helpers.GetV4SwapQuote(client.Client, addrs, key, poolID, tokenIn, amountIn)
		return uniswapQuoteMsg{quote, err}
	}
}

// fetchV4ReverseSwapQuote fetches an exact-output quote from the Uniswap V4Quoter.
func fetchV4ReverseSwapQuote(client *rpc.Client, addrs helpers.UniswapNetworkAddresses, key helpers.V4PoolKey, poolID common.Hash, tokenIn common.Address, amountOut *big.Int) tea.Cmd {
	return func() tea.Msg {
		if client == nil || client.Client == nil {
			return uniswapQuoteMsg{nil, fmt.Errorf("no RPC client")}
		}
		quote, err := helpers.GetV4ReverseSwapQuote(client.Client, addrs, key, poolID, tokenIn, amountOut)
		return uniswapQuoteMsg{quote, err}
	}
}

// poolListVisible reports whether the Pool List sub-view is on screen.
func (m model) poolListVisible() bool {
	return m.activePage == config.PageUniswap && m.uniswapShowingPoolList && !m.uniswapShowingLiquidity
}

// poolDetailView adapts the shared pool-detail cache entry for poolID to the view payload.
func (m model) poolDetailView(poolID string) uniswap.PoolDetailView {
	st, ok := m.poolDetails[poolID]
	if !ok {
		return uniswap.PoolDetailView{}
	}
	return uniswap.PoolDetailView{Loading: st.loading, Err: st.err, Data: st.data}
}

// poolPageSize is how many pools each lazy-load query fetches and renders.
const poolPageSize = 20

// poolViewKind identifies which lazily-paged pool view a page belongs to.
type poolViewKind uint8

const (
	poolViewV4Events poolViewKind = iota
	poolViewList
)

// poolPager holds the lazily-loaded rows for one pool view. Every request bumps seq;
// only the response carrying the current seq is applied, so results from superseded
// requests (older search keystrokes, overlapping reloads) are dropped.
type poolPager struct {
	rows       []store.PoolRow
	total      int
	hasMore    bool
	loading    bool
	query      string
	seq        int
	cards      map[string]string // collapsed-card render cache by pool ID
	cardsWidth int

	// expanded is the pool whose detail view currently fills the panel (nil = list shown).
	// It is a copy so the detail survives reloads that drop the row from the loaded page.
	expanded    *store.PoolRow
	listYOffset int // list scroll position to restore when the detail is closed
}

func (m *model) poolViewport(view poolViewKind) *viewport.Model {
	if view == poolViewList {
		return &m.poolListViewport
	}
	return &m.v4EventsViewport
}

func (m *model) pager(view poolViewKind) *poolPager {
	if view == poolViewList {
		return &m.poolListPager
	}
	return &m.v4Pager
}

// loadPoolPage requests limit rows at offset for view, superseding any in-flight request.
func (m *model) loadPoolPage(view poolViewKind, offset, limit int) tea.Cmd {
	if m.eventStore == nil {
		return nil
	}
	p := m.pager(view)
	p.seq++
	p.loading = true
	return loadPoolPageCmd(m.eventStore, view, p.query, m.localEndpoint(), offset, limit, p.seq)
}

// reloadPoolPager re-queries view from the top, keeping at least as many rows as are
// already loaded so scroll position survives (used when a new pool is indexed).
func (m *model) reloadPoolPager(view poolViewKind) tea.Cmd {
	return m.loadPoolPage(view, 0, max(poolPageSize, len(m.pager(view).rows)))
}

// handlePoolPage applies a page result: offset 0 replaces the rows, later offsets append.
func (m *model) handlePoolPage(msg poolPageMsg) (tea.Model, tea.Cmd) {
	p := m.pager(msg.view)
	if msg.seq != p.seq {
		return m, nil
	}
	p.loading = false
	if msg.err != nil {
		p.hasMore = false
		m.logError(fmt.Sprintf("Pool list: query failed: %s", msg.err.Error()))
		m.refreshPoolView(msg.view)
		return m, nil
	}
	if msg.offset == 0 {
		// Drop cached cards whose row data changed (e.g. new swap counts).
		old := make(map[string]store.PoolRow, len(p.rows))
		for _, r := range p.rows {
			old[r.PoolID] = r
		}
		for _, r := range msg.rows {
			if o, ok := old[r.PoolID]; ok && o != r {
				delete(p.cards, r.PoolID)
			}
		}
		p.rows = msg.rows
	} else {
		p.rows = append(p.rows, msg.rows...)
	}
	p.total = msg.total
	p.hasMore = len(msg.rows) > 0 && len(p.rows) < p.total
	m.refreshPoolView(msg.view)
	return m, nil
}

// maybeLoadMorePools fetches the next page for each visible pool view once its viewport
// is scrolled to within one screen of the end of the loaded cards. Called after every
// Update, so it covers every scroll path (keys, wheel, scrollbar drag) and keeps
// filling a tall viewport until it overflows.
func (m *model) maybeLoadMorePools() tea.Cmd {
	if m.activePage != config.PageUniswap || m.uniswapShowingLiquidity {
		return nil
	}
	view, vp := poolViewV4Events, m.v4EventsViewport
	switch {
	case m.uniswapShowingPoolList:
		view, vp = poolViewList, m.poolListViewport
	case !m.poolEventMonitorActive:
		return nil
	}
	p := m.pager(view)
	if !p.hasMore || p.loading || p.expanded != nil {
		return nil
	}
	if vp.YOffset+vp.Height < vp.TotalLineCount()-vp.Height {
		return nil
	}
	return m.loadPoolPage(view, len(p.rows), poolPageSize)
}

// poolCardCache returns view's collapsed-card cache, cleared if the render width changed.
func (m *model) poolCardCache(view poolViewKind) map[string]string {
	p := m.pager(view)
	if p.cards == nil || p.cardsWidth != m.w {
		p.cards = make(map[string]string)
		p.cardsWidth = m.w
	}
	return p.cards
}

// poolListFooter is the status line appended below the loaded cards.
func poolListFooter(p *poolPager) string {
	switch {
	case len(p.rows) == 0:
		return ""
	case p.loading:
		return "\n" + lipgloss.NewStyle().Foreground(styles.CMuted).Render("  Loading more pools…")
	case !p.hasMore:
		return "\n" + lipgloss.NewStyle().Foreground(styles.CMuted).Render("  — end of list —")
	}
	return ""
}

// refreshPoolView rebuilds one pool view's viewport content and card hit-test spans.
// With a pool expanded, the content is only that pool's detail card, stretched to fill
// the viewport; otherwise it is the list, where collapsed cards come from the render
// cache so only new or changed cards render.
func (m *model) refreshPoolView(view poolViewKind) {
	p := m.pager(view)
	vp := m.poolViewport(view)

	var content string
	var spans []uniswap.CardSpan
	switch {
	case p.expanded != nil:
		detail := m.poolDetailView(p.expanded.PoolID)
		detail.MinHeight = vp.Height
		detail.Width = vp.Width
		content, spans = uniswap.PoolCards(m.w-2, []store.PoolRow{*p.expanded}, "", p.expanded.PoolID, detail, nil)
	case view == poolViewV4Events:
		content, spans = uniswap.V4EventsContent(m.w-2, p.rows, "", uniswap.PoolDetailView{}, m.poolCardCache(view))
		content += poolListFooter(p)
	default:
		emptyMsg := "No indexed pools yet — press p to start the pool event monitor"
		switch {
		case m.eventStore == nil:
			emptyMsg = "Event store unavailable — pools can't be listed"
		case p.loading:
			emptyMsg = "Loading pools…"
		case p.query != "":
			emptyMsg = "No pools match your search"
		}
		content, spans = uniswap.PoolCards(m.w-2, p.rows, emptyMsg, "", uniswap.PoolDetailView{}, m.poolCardCache(view))
		content += poolListFooter(p)
	}

	if view == poolViewV4Events {
		m.v4EventsContent, m.v4EventsSpans = content, spans
	} else {
		m.poolListContent, m.poolListSpans = content, spans
	}
	vp.SetContent(content)
}

// refreshPoolViewports rebuilds both pool views (cheap: collapsed cards are cached).
func (m *model) refreshPoolViewports() {
	m.refreshPoolView(poolViewV4Events)
	m.refreshPoolView(poolViewList)
}

// openPoolDetail makes row's detail view fill view's panel, remembering the list
// scroll position, and fetches live pool state unless it is cached or in flight.
func (m *model) openPoolDetail(view poolViewKind, row store.PoolRow) tea.Cmd {
	p, vp := m.pager(view), m.poolViewport(view)
	p.listYOffset = vp.YOffset
	p.expanded = &row
	m.syncPoolViewportHeights()
	if view == poolViewList {
		// The search box is hidden under the detail; it must not keep taking keystrokes.
		m.poolListSearch.Blur()
	}

	var cmd tea.Cmd
	if st, ok := m.poolDetails[row.PoolID]; !ok || (!st.loading && st.err != "") {
		m.poolDetails[row.PoolID] = &poolDetailState{loading: true}
		m.logInfo(fmt.Sprintf("Pool details: querying pool %s", shortPoolID(row.PoolID)))
		cmd = fetchPoolDetailsCmd(m.rpcURL, row.PoolID, int32(row.TickSpacing))
	}
	m.refreshPoolView(view)
	vp.GotoTop()
	return cmd
}

// syncPoolViewportHeights sets both pool viewports' heights to what renderUniswapPage
// will draw: the same m.h/2-4 panel height, minus the panel chrome unless a pool
// detail is open (the detail covers the whole panel).
func (m *model) syncPoolViewportHeights() {
	panelH := helpers.Max(1, m.h/2-4)
	m.v4EventsViewport.Height = uniswap.V4EventsViewportHeight(panelH, m.v4Pager.expanded != nil)
	m.poolListViewport.Height = uniswap.PoolListViewportHeight(panelH, m.poolListPager.expanded != nil)
}

// closePoolDetail returns view's panel to the list at the scroll position it was left at.
func (m *model) closePoolDetail(view poolViewKind) {
	p, vp := m.pager(view), m.poolViewport(view)
	p.expanded = nil
	m.syncPoolViewportHeights()
	m.refreshPoolView(view)
	vp.SetYOffset(p.listYOffset)
}

// handlePoolCardClick maps a click at content line/col within view's viewport: on the
// list, a card opens its full-panel detail; on the detail, the ✕ closes it. Returns
// handled=false when the click wasn't on a card.
func (m *model) handlePoolCardClick(view poolViewKind, line, col int) (tea.Cmd, bool) {
	p := m.pager(view)
	spans := m.v4EventsSpans
	if view == poolViewList {
		spans = m.poolListSpans
	}
	for _, sp := range spans {
		if line < sp.StartLine || line >= sp.EndLine {
			continue
		}
		if sp.Expanded {
			if line <= sp.CloseLine && col >= sp.CloseX1 && col < sp.CloseX2 {
				m.closePoolDetail(view)
			}
			return nil, true
		}
		for _, r := range p.rows {
			if r.PoolID == sp.PoolID {
				return m.openPoolDetail(view, r), true
			}
		}
		return nil, true
	}
	return nil, false
}

// ---- Create Pool / Add Position (Uniswap sub-view, toggled with "c") ----

// Create Pool focusable fields, in tab order (numbering owned by the view).
const (
	cpFieldToken0     = uniswap.CreatePoolFieldToken0
	cpFieldToken1     = uniswap.CreatePoolFieldToken1
	cpFieldFee        = uniswap.CreatePoolFieldFee
	cpFieldStartPrice = uniswap.CreatePoolFieldStartPrice // only when the pool doesn't exist yet
	cpFieldRangeMode  = uniswap.CreatePoolFieldRangeMode
	cpFieldDirection  = uniswap.CreatePoolFieldDirection
	cpFieldMin        = uniswap.CreatePoolFieldMin
	cpFieldMax        = uniswap.CreatePoolFieldMax
	cpFieldAmount0    = uniswap.CreatePoolFieldAmount0
	cpFieldAmount1    = uniswap.CreatePoolFieldAmount1
	cpFieldReview     = uniswap.CreatePoolFieldReview
	cpFieldCount      = uniswap.CreatePoolFieldCount
)

// Range modes, cycled on the range-mode field.
const (
	cpRangePercent = iota // ±createPoolRangePct around the current price
	cpRangeFull
	cpRangeCustom
)

const createPoolRangePct = 0.05

// createPoolState is the V4 "New position" screen. token0/token1 are always
// sorted by address (native ETH, the zero address, is always token0), which
// is the order the pool key and all tick math use; "invert" only flips how
// prices are displayed and entered.
type createPoolState struct {
	token0, token1 uniswap.TokenOption
	feeIdx         int // index into helpers.V4FeeTiers
	presetIdx      int // index into createPoolPresets, cycled with p

	checking bool
	checked  bool
	checkErr string
	pool     helpers.V4PoolState

	refPrice  float64 // suggested starting price (token1 per token0) for new pools
	refSource string

	startPrice string // typed starting price for new pools, in display direction

	rangeMode            int
	tickLower, tickUpper int32
	invert               bool
	minInput, maxInput   string // non-empty while the user is typing a custom bound

	amount0, amount1 string
	lastEdited       int // 0 or 1: which amount the other is derived from
	amountErr        string

	bal0, bal1 *big.Int

	focus       int
	selecting   bool
	selectorFor int // 0 = token0 slot, 1 = token1 slot
	selectorIdx int
}

func (cp *createPoolState) tier() helpers.V4FeeTier { return helpers.V4FeeTiers[cp.feeIdx] }

func (cp *createPoolState) key() helpers.V4PoolKey {
	t := cp.tier()
	return helpers.V4PoolKey{Currency0: cp.token0.Address, Currency1: cp.token1.Address, Fee: t.Fee, TickSpacing: t.TickSpacing}
}

// setPair stores a and b sorted by address.
func (cp *createPoolState) setPair(a, b uniswap.TokenOption) {
	if strings.ToLower(a.Address.Hex()) > strings.ToLower(b.Address.Hex()) {
		a, b = b, a
	}
	cp.token0, cp.token1 = a, b
}

// displayPrice converts a token1-per-token0 price to the display direction.
func (cp *createPoolState) displayPrice(p float64) float64 {
	if cp.invert && p != 0 {
		return 1 / p
	}
	return p
}

// startPriceRaw is the typed starting price as token1 per token0, or 0.
func (cp *createPoolState) startPriceRaw() float64 {
	r, ok := new(big.Rat).SetString(cp.startPrice)
	if !ok || r.Sign() <= 0 {
		return 0
	}
	f, _ := r.Float64()
	return cp.displayPrice(f)
}

// currentSqrt is the pool's live sqrt price, or the typed starting price for
// a new pool; nil when neither is known.
func (cp *createPoolState) currentSqrt() *big.Int {
	if cp.pool.Exists {
		return cp.pool.SqrtPriceX96
	}
	if p := cp.startPriceRaw(); p > 0 {
		return helpers.SqrtPriceX96FromPrice(p, cp.token0.Decimals, cp.token1.Decimals)
	}
	return nil
}

func (cp *createPoolState) currentTick() (int32, bool) {
	if cp.pool.Exists {
		return cp.pool.Tick, true
	}
	if p := cp.startPriceRaw(); p > 0 {
		return helpers.V4PriceToTick(p, cp.token0.Decimals, cp.token1.Decimals), true
	}
	return 0, false
}

// currentPrice is token1 per token0 at the current/starting price, or 0.
func (cp *createPoolState) currentPrice() float64 {
	if sp := cp.currentSqrt(); sp != nil {
		return helpers.SqrtPriceX96ToPrice(sp, cp.token0.Decimals, cp.token1.Decimals)
	}
	return 0
}

func (cp *createPoolState) tickPrice(tick int32) float64 {
	return helpers.V4TickToPrice(tick, cp.token0.Decimals, cp.token1.Decimals)
}

// applyRange recomputes tickLower/tickUpper for the ±% and full-range modes.
// Custom ranges keep their ticks, seeded from ±% the first time.
func (cp *createPoolState) applyRange() {
	sp := cp.tier().TickSpacing
	switch cp.rangeMode {
	case cpRangeFull:
		cp.tickLower, cp.tickUpper = helpers.V4MinUsableTick(sp), helpers.V4MaxUsableTick(sp)
	case cpRangePercent:
		if t, ok := cp.currentTick(); ok {
			cp.tickLower, cp.tickUpper = helpers.V4PercentRangeTicks(t, createPoolRangePct, sp)
		}
	case cpRangeCustom:
		if cp.tickLower == 0 && cp.tickUpper == 0 {
			if t, ok := cp.currentTick(); ok {
				cp.tickLower, cp.tickUpper = helpers.V4PercentRangeTicks(t, createPoolRangePct, sp)
			}
		}
		cp.tickLower = helpers.SnapTickDown(cp.tickLower, sp)
		cp.tickUpper = helpers.SnapTickUp(cp.tickUpper, sp)
	}
	if cp.tickUpper <= cp.tickLower {
		cp.tickUpper = cp.tickLower + sp
	}
	cp.recomputeAmounts()
}

// displayBounds returns the (min, max) prices in display direction. In the
// inverted direction the lower tick gives the max price.
func (cp *createPoolState) displayBounds() (float64, float64) {
	lo, hi := cp.tickPrice(cp.tickLower), cp.tickPrice(cp.tickUpper)
	if cp.invert {
		return 1 / hi, 1 / lo
	}
	return lo, hi
}

// stepBound moves the displayed min (which=0) or max (which=1) bound one
// tick spacing up (dir=+1) or down (dir=-1), switching to a custom range.
func (cp *createPoolState) stepBound(which, dir int) {
	sp := cp.tier().TickSpacing
	if cp.invert {
		which, dir = 1-which, -dir // display min ↔ tickUpper, and price up = tick down
	}
	if which == 0 {
		cp.tickLower += int32(dir) * sp
	} else {
		cp.tickUpper += int32(dir) * sp
	}
	cp.rangeMode = cpRangeCustom
	cp.applyRange()
}

// commitBoundInput turns a typed min/max price into a snapped tick.
func (cp *createPoolState) commitBoundInput(which int) {
	in := &cp.minInput
	if which == 1 {
		in = &cp.maxInput
	}
	defer func() { *in = "" }()
	r, ok := new(big.Rat).SetString(*in)
	if !ok || r.Sign() <= 0 {
		return
	}
	f, _ := r.Float64()
	raw := cp.displayPrice(f)
	tick := helpers.V4PriceToTick(raw, cp.token0.Decimals, cp.token1.Decimals)
	if cp.invert {
		which = 1 - which
	}
	if which == 0 {
		cp.tickLower = tick
	} else {
		cp.tickUpper = tick
	}
	cp.rangeMode = cpRangeCustom
	cp.applyRange()
}

// depositable reports which sides the current range takes: a range entirely
// above the price is token0-only, entirely below is token1-only.
func (cp *createPoolState) depositable() (side0, side1 bool) {
	t, ok := cp.currentTick()
	if !ok {
		return true, true
	}
	return t < cp.tickUpper, t >= cp.tickLower
}

// recomputeAmounts derives the non-edited amount from the edited one.
func (cp *createPoolState) recomputeAmounts() {
	cp.amountErr = ""
	sqrtP := cp.currentSqrt()
	if sqrtP == nil {
		return
	}
	d0, d1 := cp.depositable()
	if !d0 {
		cp.amount0 = ""
		cp.lastEdited = 1
	}
	if !d1 {
		cp.amount1 = ""
		cp.lastEdited = 0
	}
	sqrtA, sqrtB := helpers.SqrtPriceAtTick(cp.tickLower), helpers.SqrtPriceAtTick(cp.tickUpper)
	if cp.lastEdited == 0 {
		a0, ok := parseUnits(cp.amount0, cp.token0.Decimals)
		if !ok || !d1 {
			return
		}
		lo := sqrtA
		if sqrtP.Cmp(sqrtA) > 0 {
			lo = sqrtP
		}
		l := helpers.LiquidityForAmount0(lo, sqrtB, a0)
		_, a1 := helpers.AmountsForLiquidity(sqrtP, sqrtA, sqrtB, l)
		cp.amount1 = formatUnits(a1, cp.token1.Decimals)
		return
	}
	a1, ok := parseUnits(cp.amount1, cp.token1.Decimals)
	if !ok || !d0 {
		return
	}
	hi := sqrtB
	if sqrtP.Cmp(sqrtB) < 0 {
		hi = sqrtP
	}
	l := helpers.LiquidityForAmount1(sqrtA, hi, a1)
	a0, _ := helpers.AmountsForLiquidity(sqrtP, sqrtA, sqrtB, l)
	cp.amount0 = formatUnits(a0, cp.token0.Decimals)
}

// mintPlan computes liquidity and the slippage-padded max amounts for the
// current inputs, failing loud on anything the packaged tx would revert on.
func (cp *createPoolState) mintPlan() (liq, max0, max1 *big.Int, err error) {
	sqrtP := cp.currentSqrt()
	if sqrtP == nil {
		return nil, nil, nil, fmt.Errorf("enter a starting price first")
	}
	a0, _ := parseUnits(cp.amount0, cp.token0.Decimals)
	a1, _ := parseUnits(cp.amount1, cp.token1.Decimals)
	if a0 == nil {
		a0 = big.NewInt(0)
	}
	if a1 == nil {
		a1 = big.NewInt(0)
	}
	sqrtA, sqrtB := helpers.SqrtPriceAtTick(cp.tickLower), helpers.SqrtPriceAtTick(cp.tickUpper)
	liq = helpers.LiquidityForAmounts(sqrtP, sqrtA, sqrtB, a0, a1)
	if liq.Sign() == 0 {
		return nil, nil, nil, fmt.Errorf("enter a deposit amount")
	}
	n0, n1 := helpers.AmountsForLiquidity(sqrtP, sqrtA, sqrtB, liq)
	pad := func(x *big.Int) *big.Int { // +0.5% slippage, matching swaps
		if x.Sign() == 0 {
			return x
		}
		y := new(big.Int).Mul(x, big.NewInt(1005))
		return y.Div(y, big.NewInt(1000)).Add(y, big.NewInt(1))
	}
	max0, max1 = pad(n0), pad(n1)
	if cp.bal0 != nil && max0.Cmp(cp.bal0) > 0 {
		return nil, nil, nil, fmt.Errorf("insufficient %s: need %s (incl. 0.5%% slippage), have %s",
			cp.token0.Symbol, formatUnits(max0, cp.token0.Decimals), formatUnits(cp.bal0, cp.token0.Decimals))
	}
	if cp.bal1 != nil && max1.Cmp(cp.bal1) > 0 {
		return nil, nil, nil, fmt.Errorf("insufficient %s: need %s (incl. 0.5%% slippage), have %s",
			cp.token1.Symbol, formatUnits(max1, cp.token1.Decimals), formatUnits(cp.bal1, cp.token1.Decimals))
	}
	return liq, max0, max1, nil
}

// createPoolView formats the Create Pool state for uniswap.RenderCreatePool.
func (m model) createPoolView() uniswap.CreatePoolView {
	cp := m.createPool
	v := uniswap.CreatePoolView{
		Token0: cp.token0.Symbol, Token1: cp.token1.Symbol,
		FeeIdx:   cp.feeIdx,
		Checking: cp.checking, Checked: cp.checked, Exists: cp.pool.Exists, CheckErr: cp.checkErr,
		RefSource: cp.refSource, StartPrice: cp.startPrice,
		RangeMode:  cp.rangeMode,
		RangeLabel: fmt.Sprintf("±%g%%", createPoolRangePct*100),
		Amount0:    cp.amount0, Amount1: cp.amount1, AmountErr: cp.amountErr,
		Focus:     cp.focus,
		Selecting: cp.selecting, SelectorIdx: cp.selectorIdx,
		Base: cp.token0.Symbol, Quote: cp.token1.Symbol,
	}
	if cp.checking {
		v.Spinner = m.spin.View()
	}
	if cp.invert {
		v.Base, v.Quote = v.Quote, v.Base
	}
	for _, t := range helpers.V4FeeTiers {
		v.FeeTiers = append(v.FeeTiers, t.Label)
	}
	if cp.bal0 != nil {
		v.Bal0 = formatUnits(cp.bal0, cp.token0.Decimals)
	}
	if cp.bal1 != nil {
		v.Bal1 = formatUnits(cp.bal1, cp.token1.Decimals)
	}
	if cp.checked || cp.checkErr != "" {
		id := cp.pool.PoolID.Hex()
		v.PoolID = id[:10] + "…" + id[len(id)-4:]
	}
	if cp.pool.Liquidity != nil {
		f, _ := new(big.Float).SetInt(cp.pool.Liquidity).Float64()
		v.Liquidity = fmt.Sprintf("%.3g", f)
	}
	v.Dep0, v.Dep1 = cp.depositable()
	if cur := cp.currentPrice(); cur > 0 {
		v.CurrentPrice = formatPriceInput(cp.displayPrice(cur))
	}
	if cp.checked {
		lo, hi := cp.displayBounds()
		cur := cp.displayPrice(cp.currentPrice())
		pct := func(p float64) string {
			if cur <= 0 {
				return ""
			}
			return fmt.Sprintf("%+.2f%% vs current", (p/cur-1)*100)
		}
		v.MinPrice, v.MaxPrice = formatPriceInput(lo), formatPriceInput(hi)
		v.MinPct, v.MaxPct = pct(lo), pct(hi)
		if cp.rangeMode == cpRangeFull {
			v.MinPrice, v.MaxPrice = "0", "∞"
			v.MinPct, v.MaxPct = "full range", "full range"
		}
	}
	if cp.minInput != "" {
		v.MinPrice, v.MinEditing = cp.minInput, true
	}
	if cp.maxInput != "" {
		v.MaxPrice, v.MaxEditing = cp.maxInput, true
	}
	if cp.selecting {
		for _, t := range m.createPoolSelectorTokens() {
			v.SelectorTokens = append(v.SelectorTokens, t.Symbol)
		}
	}
	return v
}

// parseUnits converts a decimal string to base units exactly (big.Rat, as
// the ETH send path does), truncating digits past the token's decimals.
func parseUnits(s string, decimals uint8) (*big.Int, bool) {
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() < 0 {
		return nil, false
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)))
	return new(big.Int).Quo(r.Num(), r.Denom()), true
}

// formatUnits renders base units with up to 6 decimals, trailing zeros trimmed.
func formatUnits(x *big.Int, decimals uint8) string {
	if x == nil {
		return "0"
	}
	f := new(big.Float).Quo(new(big.Float).SetInt(x), new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)))
	s := f.Text('f', 6)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}
