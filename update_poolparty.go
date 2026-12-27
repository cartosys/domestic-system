package main

import (
	"fmt"
	"math/big"
	"strings"

	"charm-wallet-tui/config"
	"charm-wallet-tui/helpers"
	"charm-wallet-tui/views/poolparty"

	tea "github.com/charmbracelet/bubbletea"
)

// reloadPoolParty fetches vault state for the active address.
func (m *model) reloadPoolParty() tea.Cmd {
	m.poolPartyOwner = m.activeAddress
	m.poolPartyErr = ""
	if m.poolPartyOwner == "" {
		m.poolPartyLoading = false
		return nil
	}
	m.poolPartyLoading = true
	return loadPoolPartyState(m.ethClient, m.poolPartyOwner, m.poolPartyVault)
}

func (m *model) handlePoolPartyState(msg poolPartyStateMsg) (tea.Model, tea.Cmd) {
	if msg.owner != m.poolPartyOwner {
		return m, nil // stale result for a previously selected address
	}
	m.poolPartyLoading = false
	if msg.err != nil {
		m.poolPartyErr = msg.err.Error()
		m.logError("Pool Party: " + msg.err.Error())
		return m, nil
	}
	m.poolPartyState = msg.state
	if msg.state.Deployed {
		m.poolPartyVault = msg.state.Vault
		m.logSuccess(fmt.Sprintf("Pool Party: %s AP in vault %s", poolparty.FormatAmount(msg.state.APBalance), msg.state.Vault.Hex()))
	} else if msg.state.LocalFork {
		m.logWarn("Pool Party: no vault deployed on this fork")
	} else {
		m.logWarn("Pool Party: no contract at " + helpers.PoolPartyAddress + " on the active RPC")
	}
	return m, nil
}

// poolPartyReady reports whether actions can be taken against loaded state.
func (m *model) poolPartyReady() bool {
	return m.poolPartyOwner != "" && !m.poolPartyLoading && m.poolPartyErr == "" && m.poolPartyState.Deployed
}

func (m *model) openPoolPartyPopup(withdraw bool) (tea.Model, tea.Cmd) {
	if !m.poolPartyReady() {
		return m, nil
	}
	m.poolPartyWithdraw = withdraw
	m.activeDialog = dialogPoolPartyAmount
	m.poolPartyFormFocused = 0
	m.poolPartyAmountErr = ""
	m.poolPartyAmountInput.SetValue("")
	return m, m.poolPartyAmountInput.Focus()
}

func (m *model) closePoolPartyPopup() {
	m.activeDialog = dialogNone
	m.poolPartyAmountInput.Blur()
	m.poolPartyAmountErr = ""
}

// poolPartyAvailable is the deposit (wallet ETH) or withdraw (AP) ceiling.
func (m *model) poolPartyAvailable() *big.Int {
	if m.poolPartyWithdraw {
		return m.poolPartyState.APBalance
	}
	return m.poolPartyState.ETHBalance
}

// parseWei18 converts a decimal amount to 18-decimal base units exactly.
func parseWei18(s string) (*big.Int, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || r.Sign() <= 0 {
		return nil, false
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)))
	return new(big.Int).Quo(r.Num(), r.Denom()), true
}

func (m *model) poolPartySetMax() (tea.Model, tea.Cmd) {
	m.poolPartyAmountInput.SetValue(formatWeiExact(m.poolPartyState.APBalance))
	m.poolPartyAmountErr = ""
	m.poolPartyFormFocused = 2
	m.poolPartyAmountInput.Blur()
	return m, nil
}

func (m *model) submitPoolParty() (tea.Model, tea.Cmd) {
	amt, ok := parseWei18(m.poolPartyAmountInput.Value())
	if ok && amt.Sign() == 0 {
		ok = false
	}
	if !ok {
		m.poolPartyAmountErr = "enter an amount greater than 0"
	} else if avail := m.poolPartyAvailable(); avail == nil || amt.Cmp(avail) > 0 {
		m.poolPartyAmountErr = "amount exceeds available balance"
	}
	if m.poolPartyAmountErr != "" {
		m.poolPartyFormFocused = 0
		return m, m.poolPartyAmountInput.Focus()
	}

	withdraw := m.poolPartyWithdraw
	m.closePoolPartyPopup()
	m.activeDialog = dialogTxResult
	m.txResultPackaging = true
	m.txResultHex = ""
	m.txResultError = ""
	m.txResultFormat = "EIP-4527"
	if withdraw {
		m.logInfo(fmt.Sprintf("Pool Party: packaging withdraw of %s AP", formatWeiExact(amt)))
		return m, packagePoolPartyRedeemTx(m.ethClient, m.poolPartyState.Vault, m.poolPartyOwner, amt, m.rpcURL)
	}
	m.logInfo(fmt.Sprintf("Pool Party: packaging deposit of %s ETH", formatWeiExact(amt)))
	return m, packagePoolPartyDepositTx(m.ethClient, m.poolPartyState.Vault, m.poolPartyOwner, amt, m.rpcURL)
}

// handlePoolPartyPopupMsg drives the amount popup. Focus order:
// input(0) → Max(1, withdraw only) → submit(2).
func (m *model) handlePoolPartyPopupMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	keyMsg, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	order := []int{0, 2}
	if m.poolPartyWithdraw {
		order = []int{0, 1, 2}
	}
	move := func(delta int) (tea.Model, tea.Cmd) {
		idx := 0
		for i, f := range order {
			if f == m.poolPartyFormFocused {
				idx = i
			}
		}
		m.poolPartyFormFocused = order[(idx+delta+len(order))%len(order)]
		if m.poolPartyFormFocused == 0 {
			return m, m.poolPartyAmountInput.Focus()
		}
		m.poolPartyAmountInput.Blur()
		return m, nil
	}

	switch keyMsg.String() {
	case "esc":
		m.closePoolPartyPopup()
		return m, nil
	case "tab", "down":
		return move(1)
	case "shift+tab", "up":
		return move(-1)
	case "enter":
		switch m.poolPartyFormFocused {
		case 0:
			return move(1)
		case 1:
			return m.poolPartySetMax()
		default:
			return m.submitPoolParty()
		}
	}
	if m.poolPartyFormFocused == 0 {
		var cmd tea.Cmd
		m.poolPartyAmountInput, cmd = m.poolPartyAmountInput.Update(keyMsg)
		return m, cmd
	}
	return m, nil
}

func (m *model) handlePoolPartyKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		return m, m.navigateTo(config.PageDappBrowser)
	case "tab", "shift+tab", "left", "right":
		m.poolPartyFocused = 1 - m.poolPartyFocused
	case "enter", " ":
		return m.openPoolPartyPopup(m.poolPartyFocused == 1)
	case "r":
		return m, m.reloadPoolParty()
	}
	return m, nil
}
