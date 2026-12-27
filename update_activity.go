package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm-wallet-tui/config"
	"charm-wallet-tui/rpc"
	"charm-wallet-tui/store"
	"charm-wallet-tui/styles"
	"charm-wallet-tui/views/activity"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/ethereum/go-ethereum/common"
)

const activityLimit = 500

// network returns the network behind the active RPC, or the zero Network
// (undetected) while disconnected or switching endpoints.
func (m *model) network() rpc.Network {
	if !m.rpcConnected || m.ethClient == nil || m.ethClient.URL != m.rpcURL {
		return rpc.Network{}
	}
	return m.ethClient.Network
}

// localEndpoint is the connected fork/dev node's endpoint, or "" on a public chain.
func (m *model) localEndpoint() string {
	if n := m.network(); n.Ephemeral() {
		return n.Endpoint
	}
	return ""
}

func (m *model) openActivity() tea.Cmd {
	m.activityReturnTo = m.activePage
	m.activityOffset, m.activityRows = 0, nil
	return m.navigateTo(config.PageActivity)
}

func (m *model) reloadActivity() tea.Cmd {
	m.activityErr = ""
	if m.eventStore == nil {
		m.activityErr = "event store unavailable: " + m.eventStoreErr
		return nil
	}
	m.activityLoading = true
	return m.refreshActivity()
}

// refreshActivity settles pending rows, deletes outdated fork/dev data for the
// connected endpoint, then reloads the rows the Activity page shows.
func (m *model) refreshActivity() tea.Cmd {
	if m.eventStore == nil {
		return nil
	}
	s, wallet, all := m.eventStore, m.activeAddress, m.activityAll
	var client *rpc.Client
	if m.network().Endpoint != "" {
		client = m.ethClient
	}
	return func() tea.Msg {
		msg := activityLoadedMsg{wallet: wallet, all: all}
		if client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			msg.result, msg.checkErr = s.ReconcileActivity(ctx, client)
		}
		var filter *common.Address
		if !all {
			a := common.HexToAddress(wallet)
			filter = &a
		}
		msg.rows, msg.err = s.ListActivity(filter, activityLimit)
		return msg
	}
}

func (m *model) handleActivityLoaded(msg activityLoadedMsg) (tea.Model, tea.Cmd) {
	if r := msg.result; r.Outdated+r.OutdatedEvent > 0 {
		m.logInfo(fmt.Sprintf("Deleted outdated fork/dev data: %d activity, %d event rows", r.Outdated, r.OutdatedEvent))
	}
	if msg.checkErr != nil {
		m.logWarn("Activity check incomplete, nothing unconfirmed was deleted: " + msg.checkErr.Error())
	}
	if msg.wallet != m.activeAddress || msg.all != m.activityAll {
		return m, nil // stale result for another wallet or scope
	}
	m.activityLoading = false
	if msg.err != nil {
		m.activityErr = msg.err.Error()
		m.logError("Activity: " + msg.err.Error())
		return m, nil
	}
	m.activityErr = ""
	m.activityCheckFailed = msg.checkErr != nil
	m.activityRows = msg.rows
	m.scrollActivity(0)
	return m, nil
}

func (m *model) scrollActivity(delta int) {
	m.activityOffset = max(0, min(m.activityOffset+delta, len(m.activityRows)-1))
}

func (m *model) handleActivityKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		return m, m.navigateTo(m.activityReturnTo)
	case "up", "k":
		m.scrollActivity(-1)
	case "down", "j":
		m.scrollActivity(1)
	case "f", "F":
		m.activityAll = !m.activityAll
		m.activityOffset, m.activityRows = 0, nil
		return m, m.reloadActivity()
	case "r", "R":
		if m.rpcURL != "" && m.network().Kind == rpc.NetworkUndetected {
			// The node was down when we connected; detect it again.
			return m, tea.Batch(m.reloadActivity(), connectRPC(m.rpcURL))
		}
		return m, m.reloadActivity()
	}
	return m, nil
}

// activityUnverified reports whether a fork/dev row couldn't be checked, either
// because another node is connected or because its own isn't answering. It may
// already be outdated.
func (m *model) activityUnverified(a store.Activity) bool {
	return a.Network.Ephemeral() && (m.activityCheckFailed || a.Network.Endpoint != m.network().Endpoint)
}

func (m *model) renderActivityPage(headerPanel string) (pageContent, nav string) {
	nav = activity.Nav(m.w-2, m.activityAll)
	height := m.h - lipgloss.Height(headerPanel) - lipgloss.Height(nav) - 4 // panel border and padding
	if m.logEnabled {
		height -= 9
	}
	names := make(map[string]string, len(m.accounts))
	for _, w := range m.accounts {
		names[strings.ToLower(w.Address)] = w.Name
	}
	c := activity.Render(m.contentW-6, height, activity.PageState{
		Rows:        m.activityRows,
		Offset:      m.activityOffset,
		Loading:     m.activityLoading,
		Err:         m.activityErr,
		Wallet:      m.activeAddress,
		AllWallets:  m.activityAll,
		WalletNames: names,
		Unverified:  m.activityUnverified,
	})
	return styles.PanelStyle.Width(m.contentW).Render(c), nav
}
