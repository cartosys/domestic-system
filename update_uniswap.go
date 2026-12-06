package main

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"charm-wallet-tui/config"
	"charm-wallet-tui/helpers"
	"charm-wallet-tui/views/uniswap"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ethereum/go-ethereum/common"
)

func (m *model) handleUniswapKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Handle transaction result panel first
	if m.activeDialog == dialogScanTx {
		return m.handleScanTxKey(msg)
	}

	if m.activeDialog == dialogTxResult {
		var vpCmd tea.Cmd
		m.txQRViewport, vpCmd = m.txQRViewport.Update(msg)
		switch msg.String() {
		case "ctrl+c":
			if m.txResultHex != "" {
				m.logInfo("Copied EIP-4527 transaction to clipboard")
				return m, tea.Batch(vpCmd, copyTxJsonToClipboard(m.txResultHex))
			}
			return m, vpCmd
		case "enter":
			return m.openScanTxDialog()
		case "esc":
			m.activeDialog = dialogNone
			m.txResultHex = ""
			m.txResultEIP681 = ""
			m.txResultError = ""
			m.txResultPackaging = false
			return m, nil
		}
		return m, vpCmd
	}

	// Handle Pool List view
	if m.uniswapShowingPoolList {
		return m.handlePoolListKey(msg)
	}

	// Handle Create Pool / Add Position view
	if m.uniswapShowingCreatePool {
		return m.handleCreatePoolKey(msg)
	}

	// Handle liquidity positions view
	if m.uniswapShowingLiquidity {
		switch msg.String() {
		case "esc", "q", "Q":
			m.uniswapShowingLiquidity = false
			return m, nil
		case "up", "k":
			if m.liquidityFocusedIdx > 0 {
				m.liquidityFocusedIdx--
			}
			return m, nil
		case "down", "j":
			if m.liquidityFocusedIdx < len(m.liquidityPositions)-1 {
				m.liquidityFocusedIdx++
			}
			return m, nil
		case "l":
			m.logEnabled = !m.logEnabled
			return m, nil
		}
		return m, nil
	}

	// Handle token selector popup
	if m.uniswapShowingSelector {
		switch msg.String() {
		case "esc":
			m.uniswapShowingSelector = false
			return m, nil
		case "up", "k":
			if m.uniswapSelectorIdx > 0 {
				m.uniswapSelectorIdx--
			}
			return m, nil
		case "down", "j":
			// Build token list from wallet details
			tokens := m.buildTokenList()
			if m.uniswapSelectorIdx < len(tokens)-1 {
				m.uniswapSelectorIdx++
			}
			return m, nil
		case "enter":
			// Select token and close selector
			if m.uniswapSelectorFor == 0 {
				m.uniswapFromTokenIdx = m.uniswapSelectorIdx
			} else {
				m.uniswapToTokenIdx = m.uniswapSelectorIdx
			}
			m.uniswapShowingSelector = false
			// Trigger quote fetch since token selection changed
			return m, m.maybeRequestUniswapQuote()
		}
		return m, nil
	}

	// Main swap interface controls
	switch msg.String() {
	case "esc":
		if m.poolEventMonitorActive && m.v4Pager.expanded != nil {
			m.closePoolDetail(poolViewV4Events)
			return m, nil
		}
		if m.poolEventMonitor != nil {
			m.poolEventMonitor.Stop()
			m.poolEventMonitor = nil
			m.poolEventMonitorActive = false
		}
		return m, m.navigateTo(config.PageDappBrowser)

	case "up", "k":
		// Navigate up through fields
		if m.uniswapFocusedField > 0 {
			// If leaving To field with value, trigger reverse quote
			if m.uniswapFocusedField == 1 && m.uniswapEditingTo && m.uniswapToAmount != "" && m.uniswapToAmount != "0" {
				m.uniswapFocusedField--
				m.uniswapEditingFrom = false
				m.uniswapEditingTo = false
				return m, m.maybeRequestReverseUniswapQuote()
			}
			m.uniswapFocusedField--
			// Reset editing flags when navigating to a field
			if m.uniswapFocusedField == 0 {
				m.uniswapEditingFrom = false
			} else if m.uniswapFocusedField == 1 {
				m.uniswapEditingTo = false
			}
		}
		return m, nil

	case "down", "j":
		// Navigate down through fields
		if m.uniswapFocusedField < 2 {
			// If leaving From field, trigger forward quote
			if m.uniswapFocusedField == 0 && m.uniswapEditingFrom && m.uniswapFromAmount != "" && m.uniswapFromAmount != "0" {
				m.uniswapFocusedField++
				if m.uniswapFocusedField == 1 {
					m.uniswapEditingTo = false
				}
				return m, m.maybeRequestUniswapQuote()
			}
			// If leaving To field, trigger reverse quote
			if m.uniswapFocusedField == 1 && m.uniswapEditingTo && m.uniswapToAmount != "" && m.uniswapToAmount != "0" {
				m.uniswapFocusedField++
				m.uniswapEditingTo = false
				return m, m.maybeRequestReverseUniswapQuote()
			}
			m.uniswapFocusedField++
			if m.uniswapFocusedField == 1 {
				m.uniswapEditingTo = false
			}
		}
		return m, nil

	case "tab":
		// Cycle through fields
		// If leaving From field, trigger forward quote
		if m.uniswapFocusedField == 0 && m.uniswapEditingFrom && m.uniswapFromAmount != "" && m.uniswapFromAmount != "0" {
			m.uniswapFocusedField = (m.uniswapFocusedField + 1) % 3
			// Reset editing flags when entering a field
			if m.uniswapFocusedField == 1 {
				m.uniswapEditingTo = false
			}
			return m, m.maybeRequestUniswapQuote()
		}
		// If leaving To field, trigger reverse quote
		if m.uniswapFocusedField == 1 && m.uniswapEditingTo && m.uniswapToAmount != "" && m.uniswapToAmount != "0" {
			m.uniswapFocusedField = (m.uniswapFocusedField + 1) % 3
			m.uniswapEditingTo = false
			return m, m.maybeRequestReverseUniswapQuote()
		}
		m.uniswapFocusedField = (m.uniswapFocusedField + 1) % 3
		// Reset editing flags when entering a field
		if m.uniswapFocusedField == 0 {
			m.uniswapEditingFrom = false
		} else if m.uniswapFocusedField == 1 {
			m.uniswapEditingTo = false
		}
		return m, nil

	case "shift+tab":
		// Cycle through fields in reverse
		// If leaving From field, trigger forward quote
		if m.uniswapFocusedField == 0 && m.uniswapEditingFrom && m.uniswapFromAmount != "" && m.uniswapFromAmount != "0" {
			m.uniswapFocusedField = (m.uniswapFocusedField - 1 + 3) % 3
			// Reset editing flags when entering a field
			if m.uniswapFocusedField == 1 {
				m.uniswapEditingTo = false
			}
			return m, m.maybeRequestUniswapQuote()
		}
		// If leaving To field, trigger reverse quote
		if m.uniswapFocusedField == 1 && m.uniswapEditingTo && m.uniswapToAmount != "" && m.uniswapToAmount != "0" {
			m.uniswapFocusedField = (m.uniswapFocusedField - 1 + 3) % 3
			m.uniswapEditingFrom = false
			m.uniswapEditingTo = false
			return m, m.maybeRequestReverseUniswapQuote()
		}
		m.uniswapFocusedField = (m.uniswapFocusedField - 1 + 3) % 3
		// Reset editing flags when entering a field
		if m.uniswapFocusedField == 0 {
			m.uniswapEditingFrom = false
		} else if m.uniswapFocusedField == 1 {
			m.uniswapEditingTo = false
		}
		return m, nil

	case "enter":
		if m.uniswapFocusedField == 0 {
			// If user has been editing, move to next field instead of opening selector
			if m.uniswapEditingFrom {
				if m.uniswapFromAmount != "" {
					m.uniswapFocusedField++
					m.uniswapEditingTo = false
					return m, m.maybeRequestUniswapQuote()
				}
				m.uniswapFocusedField++
				m.uniswapEditingTo = false
				return m, nil
			}
			// Otherwise, open token selector for "from" field
			var cmd tea.Cmd
			if m.uniswapFromAmount != "" {
				cmd = m.maybeRequestUniswapQuote()
			}
			m.uniswapShowingSelector = true
			m.uniswapSelectorFor = 0
			m.uniswapSelectorIdx = m.uniswapFromTokenIdx
			return m, cmd
		} else if m.uniswapFocusedField == 1 {
			// If user has been editing To field, move to next field and trigger reverse quote
			if m.uniswapEditingTo {
				if m.uniswapToAmount != "" && m.uniswapToAmount != "0" {
					m.uniswapFocusedField++
					m.uniswapEditingTo = false
					return m, m.maybeRequestReverseUniswapQuote()
				}
				m.uniswapFocusedField++
				m.uniswapEditingTo = false
				return m, nil
			}
			// Otherwise, open token selector for "to" field
			m.uniswapShowingSelector = true
			m.uniswapSelectorFor = 1
			m.uniswapSelectorIdx = m.uniswapToTokenIdx
			return m, nil
		} else if m.uniswapFocusedField == 2 {
			return m.executeUniswapSwap()
		}
		return m, nil

	case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", ".":
		if m.uniswapFocusedField == 0 {
			v, e, ok := appendNumericInput(m.uniswapFromAmount, m.uniswapEditingFrom, msg.String())
			if !ok {
				return m, nil
			}
			m.uniswapFromAmount, m.uniswapEditingFrom = v, e
			return m, nil
		} else if m.uniswapFocusedField == 1 {
			v, e, ok := appendNumericInput(m.uniswapToAmount, m.uniswapEditingTo, msg.String())
			if !ok {
				return m, nil
			}
			m.uniswapToAmount, m.uniswapEditingTo = v, e
			return m, nil
		}
		return m, nil

	case "backspace":
		// Delete last character from amount
		if m.uniswapFocusedField == 0 && len(m.uniswapFromAmount) > 0 {
			m.uniswapFromAmount = m.uniswapFromAmount[:len(m.uniswapFromAmount)-1]
			m.uniswapEditingFrom = true // Mark that user is actively editing
			// Quote will be fetched when user leaves the field
			return m, nil
		} else if m.uniswapFocusedField == 1 && len(m.uniswapToAmount) > 0 {
			m.uniswapToAmount = m.uniswapToAmount[:len(m.uniswapToAmount)-1]
			m.uniswapEditingTo = true // Mark that user is actively editing
			return m, nil
		}
		return m, nil

	case "m", "M":
		// Max: populate From field with full balance
		if m.uniswapFocusedField == 0 {
			tokens := m.buildTokenList()
			if m.uniswapFromTokenIdx >= 0 && m.uniswapFromTokenIdx < len(tokens) {
				fromToken := tokens[m.uniswapFromTokenIdx]
				if fromToken.Balance != nil && fromToken.Balance.Sign() > 0 {
					// Convert balance to decimal string
					divisor := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(fromToken.Decimals)), nil))
					balanceFloat := new(big.Float).Quo(new(big.Float).SetInt(fromToken.Balance), divisor)
					m.uniswapFromAmount = balanceFloat.Text('f', 6)
					m.uniswapEditingFrom = true // Mark that user is actively editing
					// Trigger quote fetch immediately for max
					m.logInfo(fmt.Sprintf("Max balance: %s %s", m.uniswapFromAmount, fromToken.Symbol))
					return m, m.maybeRequestUniswapQuote()
				}
			}
		}
		return m, nil

	case "q", "Q":
		m.uniswapShowingLiquidity = true
		m.liquidityFocusedIdx = 0
		if m.activeAddress != "" && m.rpcURL != "" {
			m.liquidityLoading = true
			m.liquidityPositions = nil
			m.liquidityErr = ""
			m.logInfo(fmt.Sprintf("Fetching V4 liquidity positions for %s…", helpers.ShortenAddr(m.activeAddress)))
			return m, fetchLiquidityPositions(m.rpcURL, common.HexToAddress(m.activeAddress))
		}
		return m, nil

	case "c", "C":
		return m.openCreatePool()

	case "o", "O":
		m.uniswapShowingPoolList = true
		m.poolListPager.query = m.poolListSearch.Value()
		m.poolListPager.expanded = nil
		m.poolListViewport.GotoTop()
		cmd := m.loadPoolPage(poolViewList, 0, poolPageSize)
		m.refreshPoolView(poolViewList)
		return m, tea.Batch(m.poolListSearch.Focus(), cmd)

	case "p", "P":
		if m.poolEventMonitorActive {
			// Stop the monitor
			if m.poolEventMonitor != nil {
				m.poolEventMonitor.Stop()
				m.poolEventMonitor = nil
			}
			m.poolEventMonitorActive = false
			m.logInfo("Pool Event Monitor stopped")
		} else {
			// Start the monitor
			monitor := helpers.NewPoolEventMonitor()
			monitor.Start(m.rpcURL)
			m.poolEventMonitor = monitor
			m.poolEventMonitorActive = true
			m.focusedPanel = focusedPanelV4Events
			m.logInfo("Pool Event Monitor starting… (requires wss:// RPC endpoint)")
			var startCmds []tea.Cmd
			startCmds = append(startCmds, waitForPoolEvent(monitor), waitForPoolEventData(monitor))
			m.v4Pager.expanded = nil
			m.v4EventsViewport.GotoTop()
			startCmds = append(startCmds, m.loadPoolPage(poolViewV4Events, 0, poolPageSize))
			return m, tea.Batch(startCmds...)
		}
		return m, nil

	case "b", "B":
		if m.v4BlockScanActive {
			if m.v4BlockScanner != nil {
				m.v4BlockScanner.Stop()
				m.v4BlockScanner = nil
			}
			m.v4BlockScanActive = false
			m.logInfo("V4 block scan cancelled")
		} else {
			scanner := helpers.NewV4BlockScanner()
			scanner.Start(m.rpcURL, 24686488, common.HexToAddress("0x5857bCe5490545a89598b9992DD0D409C4C20d86"))
			m.v4BlockScanner = scanner
			m.v4BlockScanActive = true
			m.logInfo("V4 block scan started (block 24686488)…")
			return m, waitForV4BlockScanLine(scanner)
		}
		return m, nil
	}
	return m, nil
}

// focusUniswapField moves focus to target (0=From, 1=To, 2=Swap), firing the
// same "leaving field" quote refresh the up/down/tab keyboard handlers
// trigger when the field being left still has an uncommitted typed amount.
// Used by the From/To box mouse-click regions so clicking behaves
// identically to tabbing there.
func (m *model) focusUniswapField(target int) tea.Cmd {
	if m.uniswapFocusedField == 0 && target != 0 && m.uniswapEditingFrom && m.uniswapFromAmount != "" && m.uniswapFromAmount != "0" {
		m.uniswapFocusedField = target
		if target == 1 {
			m.uniswapEditingTo = false
		}
		return m.maybeRequestUniswapQuote()
	}
	if m.uniswapFocusedField == 1 && target != 1 && m.uniswapEditingTo && m.uniswapToAmount != "" && m.uniswapToAmount != "0" {
		m.uniswapFocusedField = target
		m.uniswapEditingTo = false
		return m.maybeRequestReverseUniswapQuote()
	}
	m.uniswapFocusedField = target
	if target == 0 {
		m.uniswapEditingFrom = false
	} else if target == 1 {
		m.uniswapEditingTo = false
	}
	return nil
}

// executeUniswapSwap packages and displays the swap transaction QR — the
// same action the keyboard Enter key performs when focused on the Swap
// button (field 2). Shared with the Swap button's mouse-click region.
func (m *model) executeUniswapSwap() (tea.Model, tea.Cmd) {
	if m.uniswapFromAmount == "" || m.uniswapToAmount == "" {
		m.logError("Please enter an amount and get a quote first")
		return m, nil
	}
	if m.uniswapQuote == nil {
		m.logError("Please get a swap quote first")
		return m, nil
	}

	tokens := m.buildTokenList()
	if m.uniswapFromTokenIdx < 0 || m.uniswapFromTokenIdx >= len(tokens) {
		return m, nil
	}
	if m.uniswapToTokenIdx < 0 || m.uniswapToTokenIdx >= len(tokens) {
		return m, nil
	}

	fromToken := tokens[m.uniswapFromTokenIdx]
	toToken := tokens[m.uniswapToTokenIdx]

	// Apply 0.5% slippage tolerance: amountOutMin = amountOut * 995 / 1000
	amountOutMin := new(big.Int).Mul(m.uniswapQuote.AmountOut, big.NewInt(995))
	amountOutMin.Div(amountOutMin, big.NewInt(1000))

	toTok := tokens[m.uniswapToTokenIdx]
	divisor := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(toTok.Decimals)), nil))
	minHuman := new(big.Float).Quo(new(big.Float).SetInt(amountOutMin), divisor).Text('f', 6)
	m.logInfo(fmt.Sprintf("Packaging swap: %s %s → %s %s (min out: %s, 0.5%% slippage)", m.uniswapFromAmount, fromToken.Symbol, m.uniswapToAmount, toToken.Symbol, minHuman))
	m.activeDialog = dialogTxResult
	m.txResultPackaging = true
	m.txResultHex = ""
	m.txResultError = ""
	m.txResultFormat = "EIP-4527"
	if m.uniswapQuote.IsV4 {
		return m, packageSwapTransactionV4(m.ethClient, m.activeAddress, fromToken, toToken, m.uniswapLastV4Key, m.uniswapFromAmount, amountOutMin, m.rpcURL, m.chainID())
	}
	if m.uniswapQuote.IsV3 {
		return m, packageSwapTransactionV3(m.ethClient, m.activeAddress, fromToken, toToken, m.uniswapLastFee, m.uniswapFromAmount, amountOutMin, m.rpcURL, m.chainID())
	}
	return m, packageSwapTransaction(m.ethClient, m.activeAddress, fromToken, toToken, m.uniswapFromAmount, amountOutMin, m.rpcURL, m.chainID())
}

// handlePoolListKey handles keys while the Pool List sub-view is shown. With the search
// box focused, text keys edit the ticker filter; scroll keys always scroll the list.
func (m *model) handlePoolListKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		if m.poolListPager.expanded != nil {
			m.closePoolDetail(poolViewList)
			return m, nil
		}
		m.uniswapShowingPoolList = false
		m.poolListSearch.Blur()
		return m, nil
	case "tab":
		if m.poolListPager.expanded != nil {
			return m, nil
		}
		if m.poolListSearch.Focused() {
			m.poolListSearch.Blur()
			return m, nil
		}
		return m, m.poolListSearch.Focus()
	case "up", "down", "pgup", "pgdown":
		var cmd tea.Cmd
		m.poolListViewport, cmd = m.poolListViewport.Update(msg)
		return m, cmd
	}

	// The search box is hidden under an open pool detail: ignore tab, "/" and typing.
	if m.poolListPager.expanded != nil {
		return m, nil
	}

	// While the list (not the search box) has focus, all-motion mouse mode is on
	// (textInputActive() is false), so stray SGR mouse sequences can arrive as
	// KeyRunes — never forward unfocused keystrokes into the search input.
	if !m.poolListSearch.Focused() {
		switch msg.String() {
		case "o", "O":
			m.uniswapShowingPoolList = false
			return m, nil
		case "/":
			return m, m.poolListSearch.Focus()
		}
		return m, nil
	}
	return m, m.updatePoolListSearch(msg)
}

// updatePoolListSearch forwards msg to the search input and re-filters on change.
func (m *model) updatePoolListSearch(msg tea.KeyMsg) tea.Cmd {
	before := m.poolListSearch.Value()
	var cmd tea.Cmd
	m.poolListSearch, cmd = m.poolListSearch.Update(msg)
	if m.poolListSearch.Value() != before {
		m.poolListPager.query = m.poolListSearch.Value()
		m.poolListViewport.GotoTop()
		cmd = tea.Batch(cmd, m.loadPoolPage(poolViewList, 0, poolPageSize))
	}
	return cmd
}

// openCreatePool opens the V4 "New position" screen with the default pair
// (ETH / AAVE, 0.3%) and starts the pool-existence check and balance load.
func (m *model) openCreatePool() (tea.Model, tea.Cmd) {
	tokens := m.buildTokenList()
	cp := createPoolState{feeIdx: 2, rangeMode: cpRangePercent, focus: cpFieldAmount0}
	var b uniswap.TokenOption
	if aave := helpers.UniswapAddressesForChain(m.chainID()).AAVE; aave != (common.Address{}) {
		b = uniswap.TokenOption{Symbol: "AAVE", Decimals: 18, Address: aave}
	} else if len(tokens) > 1 {
		b = tokens[1]
		m.logWarn(fmt.Sprintf("AAVE not configured on this chain — defaulting to %s", b.Symbol))
	} else {
		m.logError("No token available to pair with ETH on this chain")
		return m, nil
	}
	cp.setPair(tokens[0], b)
	m.createPool = cp
	m.uniswapShowingCreatePool = true
	return m, m.refreshCreatePool()
}

// refreshCreatePool re-runs the pool check and balance load for the current
// pair and fee tier, clearing results that belonged to the old key.
func (m *model) refreshCreatePool() tea.Cmd {
	cp := &m.createPool
	cp.checking, cp.checked, cp.checkErr = true, false, ""
	cp.pool = helpers.V4PoolState{}
	cp.refPrice, cp.refSource = 0, ""
	cp.bal0, cp.bal1 = nil, nil
	m.logInfo(fmt.Sprintf("Checking V4 %s/%s %s pool…", cp.token0.Symbol, cp.token1.Symbol, cp.tier().Label))
	cmds := []tea.Cmd{checkCreatePool(m.rpcURL, cp.key(), cp.token0.Decimals, cp.token1.Decimals)}
	if m.activeAddress != "" {
		cmds = append(cmds, fetchCreatePoolBalances(m.ethClient, m.activeAddress, cp.token0, cp.token1))
	}
	return tea.Batch(cmds...)
}

func (m *model) handleCreatePoolCheck(msg createPoolCheckMsg) (tea.Model, tea.Cmd) {
	cp := &m.createPool
	if msg.key != cp.key() {
		return m, nil // stale: pair or fee changed since this check started
	}
	cp.checking = false
	if msg.err != nil {
		cp.checkErr = msg.err.Error()
		m.logError("V4 pool check failed: " + msg.err.Error())
		return m, nil
	}
	cp.checked = true
	cp.pool = msg.state
	if msg.state.Exists {
		m.logInfo(fmt.Sprintf("Pool exists (tick %d) — adding a position", msg.state.Tick))
		if cp.focus == cpFieldStartPrice {
			cp.focus = cpFieldAmount0
		}
	} else {
		cp.refPrice, cp.refSource = msg.refPrice, msg.refSource
		if msg.refPrice > 0 && cp.startPrice == "" {
			cp.startPrice = formatPriceInput(cp.displayPrice(msg.refPrice))
		}
		if msg.refPrice > 0 {
			m.logInfo("Pool not initialized — starting price suggested from the " + msg.refSource)
		} else {
			m.logWarn("Pool not initialized and no reference price found — enter a starting price")
			cp.focus = cpFieldStartPrice
		}
	}
	cp.applyRange()
	return m, nil
}

func (m *model) handleCreatePoolBalances(msg createPoolBalancesMsg) (tea.Model, tea.Cmd) {
	cp := &m.createPool
	if msg.owner != m.activeAddress || msg.token0 != cp.token0.Address || msg.token1 != cp.token1.Address {
		return m, nil
	}
	if msg.err != nil {
		m.logError("Balance load failed: " + msg.err.Error())
		return m, nil
	}
	cp.bal0, cp.bal1 = msg.bal0, msg.bal1
	return m, nil
}

// createPoolFieldEnabled reports whether a field is part of the tab order
// for the current pool state.
func (cp *createPoolState) fieldEnabled(f int) bool {
	d0, d1 := cp.depositable()
	switch f {
	case cpFieldStartPrice:
		return cp.checked && !cp.pool.Exists
	case cpFieldAmount0:
		return d0
	case cpFieldAmount1:
		return d1
	}
	return true
}

// moveCreatePoolFocus moves focus by dir, committing any typed min/max bound
// on the field being left.
func (m *model) moveCreatePoolFocus(dir int) {
	cp := &m.createPool
	m.commitCreatePoolField()
	f := cp.focus
	for i := 0; i < cpFieldCount; i++ {
		f = (f + dir + cpFieldCount) % cpFieldCount
		if cp.fieldEnabled(f) {
			cp.focus = f
			return
		}
	}
}

func (m *model) commitCreatePoolField() {
	cp := &m.createPool
	switch {
	case cp.focus == cpFieldMin && cp.minInput != "":
		cp.commitBoundInput(0)
	case cp.focus == cpFieldMax && cp.maxInput != "":
		cp.commitBoundInput(1)
	}
}

// createPoolSelectorTokens is the token list offered in the pair selector:
// the swap token list, plus the current pair's tokens if they aren't on it.
func (m *model) createPoolSelectorTokens() []uniswap.TokenOption {
	tokens := m.buildTokenList()
	for _, t := range []uniswap.TokenOption{m.createPool.token0, m.createPool.token1} {
		found := false
		for _, o := range tokens {
			if o.Address == t.Address {
				found = true
				break
			}
		}
		if !found {
			tokens = append(tokens, t)
		}
	}
	return tokens
}

func (m *model) handleCreatePoolKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	cp := &m.createPool
	key := msg.String()

	if cp.selecting {
		tokens := m.createPoolSelectorTokens()
		switch key {
		case "esc":
			cp.selecting = false
		case "up", "k":
			if cp.selectorIdx > 0 {
				cp.selectorIdx--
			}
		case "down", "j":
			if cp.selectorIdx < len(tokens)-1 {
				cp.selectorIdx++
			}
		case "enter":
			cp.selecting = false
			picked := tokens[cp.selectorIdx]
			other := cp.token1
			if cp.selectorFor == 1 {
				other = cp.token0
			}
			if picked.Address == other.Address {
				m.logError("Pick two different tokens")
				return m, nil
			}
			cp.setPair(picked, other)
			cp.startPrice, cp.amount0, cp.amount1 = "", "", ""
			cp.tickLower, cp.tickUpper = 0, 0
			return m, m.refreshCreatePool()
		}
		return m, nil
	}

	switch key {
	case "esc":
		m.uniswapShowingCreatePool = false
		return m, nil
	case "tab", "down":
		m.moveCreatePoolFocus(1)
		return m, nil
	case "shift+tab", "up":
		m.moveCreatePoolFocus(-1)
		return m, nil
	}

	switch cp.focus {
	case cpFieldToken0, cpFieldToken1:
		if key == "enter" {
			cp.selecting = true
			cp.selectorFor = cp.focus - cpFieldToken0
			cp.selectorIdx = 0
		}
	case cpFieldFee:
		if d := cycleDir(key); d != 0 {
			cp.feeIdx = (cp.feeIdx + d + len(helpers.V4FeeTiers)) % len(helpers.V4FeeTiers)
			cp.startPrice = ""
			return m, m.refreshCreatePool()
		}
	case cpFieldRangeMode:
		if d := cycleDir(key); d != 0 {
			cp.rangeMode = (cp.rangeMode + d + 3) % 3
			cp.applyRange()
		}
	case cpFieldDirection:
		if cycleDir(key) != 0 {
			if p := cp.startPriceRaw(); p > 0 {
				cp.invert = !cp.invert
				cp.startPrice = formatPriceInput(cp.displayPrice(p))
			} else {
				cp.invert = !cp.invert
			}
		}
	case cpFieldStartPrice:
		if editNumeric(&cp.startPrice, key) {
			cp.applyRange()
		} else if key == "enter" {
			m.moveCreatePoolFocus(1)
		}
	case cpFieldMin, cpFieldMax:
		which := cp.focus - cpFieldMin
		in := &cp.minInput
		if which == 1 {
			in = &cp.maxInput
		}
		switch key {
		case "+", "=":
			*in = ""
			cp.stepBound(which, 1)
		case "-", "_":
			*in = ""
			cp.stepBound(which, -1)
		case "enter":
			m.commitCreatePoolField()
		default:
			editNumeric(in, key)
		}
	case cpFieldAmount0, cpFieldAmount1:
		side := cp.focus - cpFieldAmount0
		amt := &cp.amount0
		if side == 1 {
			amt = &cp.amount1
		}
		switch {
		case key == "m" || key == "M":
			m.setCreatePoolMax(side)
		case editNumeric(amt, key):
			cp.lastEdited = side
			cp.recomputeAmounts()
		case key == "enter":
			m.moveCreatePoolFocus(1)
		}
	case cpFieldReview:
		if key == "enter" {
			return m.reviewCreatePool()
		}
	}
	return m, nil
}

// createPoolGasReserve is held back from a native-ETH Max deposit for gas.
var createPoolGasReserve = big.NewInt(1e16) // 0.01 ETH

func (m *model) setCreatePoolMax(side int) {
	cp := &m.createPool
	tok, bal, amt := cp.token0, cp.bal0, &cp.amount0
	if side == 1 {
		tok, bal, amt = cp.token1, cp.bal1, &cp.amount1
	}
	if bal == nil {
		m.logError("Balance not loaded yet")
		return
	}
	v := new(big.Int).Set(bal)
	if tok.IsETH {
		v.Sub(v, createPoolGasReserve)
		if v.Sign() < 0 {
			v.SetInt64(0)
		}
		m.logInfo("Max ETH keeps 0.01 ETH back for gas")
	}
	*amt = formatUnits(v, tok.Decimals)
	cp.lastEdited = side
	cp.recomputeAmounts()
}

// reviewCreatePool validates the inputs and packages the mint tx QR.
func (m *model) reviewCreatePool() (tea.Model, tea.Cmd) {
	cp := &m.createPool
	if m.activeAddress == "" {
		m.logError("Select a wallet first")
		return m, nil
	}
	if !cp.checked {
		m.logError("Pool check hasn't finished yet")
		return m, nil
	}
	liq, max0, max1, err := cp.mintPlan()
	if err != nil {
		cp.amountErr = err.Error()
		m.logError(err.Error())
		return m, nil
	}
	p := helpers.V4MintParams{Key: cp.key(), TickLower: cp.tickLower, TickUpper: cp.tickUpper,
		Liquidity: liq, Amount0Max: max0, Amount1Max: max1}
	action := "Add position"
	if !cp.pool.Exists {
		p.InitSqrtPriceX96 = cp.currentSqrt()
		action = "Create pool + position"
	}
	lo, hi := cp.displayBounds()
	base, quote := cp.token0.Symbol, cp.token1.Symbol
	if cp.invert {
		base, quote = quote, base
	}
	summary := fmt.Sprintf("Uniswap V4 %s (%s/%s %s)\nRange: %s – %s %s per %s (ticks %d…%d)\nDeposit max: %s %s + %s %s (0.5%% slippage)",
		action, cp.token0.Symbol, cp.token1.Symbol, cp.tier().Label,
		formatPriceInput(lo), formatPriceInput(hi), quote, base, cp.tickLower, cp.tickUpper,
		formatUnits(max0, cp.token0.Decimals), cp.token0.Symbol, formatUnits(max1, cp.token1.Decimals), cp.token1.Symbol)
	m.logInfo("Packaging " + strings.ToLower(action) + "…")
	m.activeDialog = dialogTxResult
	m.txResultPackaging = true
	m.txResultHex = ""
	m.txResultError = ""
	m.txResultFormat = "EIP-4527"
	return m, packageV4MintTransaction(m.ethClient, m.activeAddress, cp.token0, cp.token1, p, summary, m.rpcURL, m.chainID())
}

// cycleDir maps left/right/enter/space to a cycle direction for toggle fields.
func cycleDir(key string) int {
	switch key {
	case "left":
		return -1
	case "right", "enter", " ", "space":
		return 1
	}
	return 0
}

// editNumeric applies a digit/./backspace key to a decimal input, reporting
// whether it changed.
func editNumeric(s *string, key string) bool {
	switch {
	case len(key) == 1 && key >= "0" && key <= "9":
		*s += key
	case key == "." && !strings.Contains(*s, "."):
		if *s == "" {
			*s = "0"
		}
		*s += "."
	case key == "backspace" && *s != "":
		*s = (*s)[:len(*s)-1]
	default:
		return false
	}
	return true
}

// formatPriceInput renders a price with ~6 significant digits, no exponent,
// so it stays editable with the digit keys.
func formatPriceInput(p float64) string {
	if p <= 0 || math.IsInf(p, 0) || math.IsNaN(p) {
		return ""
	}
	dec := 5 - int(math.Floor(math.Log10(p)))
	if dec < 0 {
		dec = 0
	}
	if dec > 18 {
		dec = 18
	}
	s := strconv.FormatFloat(p, 'f', dec, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}
