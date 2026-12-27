package activity

import (
	"fmt"
	"math/big"
	"strings"
	"unicode"

	"charm-wallet-tui/helpers"
	"charm-wallet-tui/rpc"
	"charm-wallet-tui/store"
	"charm-wallet-tui/styles"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Nav renders the Activity page's bottom key bar.
func Nav(width int, allWallets bool) string {
	scope := "all wallets"
	if allWallets {
		scope = "active wallet"
	}
	return styles.NavStyle.Width(width).Render(strings.Join([]string{
		styles.Key("↑/↓") + " scroll",
		styles.Key("f") + " " + scope,
		styles.Key("r") + " recheck",
		styles.Key("l") + " logger",
		styles.Key("Esc") + " back",
	}, "   "))
}

// Badge renders the network flag shown in the header and on each row.
func Badge(kind rpc.NetworkKind) string {
	color := styles.CMuted
	switch kind {
	case rpc.NetworkMainnet:
		color = styles.CAccent
	case rpc.NetworkTestnet:
		color = styles.CAccent2
	case rpc.NetworkFork, rpc.NetworkDev:
		color = styles.CWarn
	case rpc.NetworkUndetected:
		kind = rpc.NetworkUnknown
	}
	return lipgloss.NewStyle().Foreground(color).Bold(true).Render("[" + strings.ToUpper(string(kind)) + "]")
}

// PageState is everything Render needs from the model.
type PageState struct {
	Rows        []store.Activity
	Offset      int
	Loading     bool
	Err         string
	Wallet      string
	AllWallets  bool
	WalletNames map[string]string // lower-case address → nickname
	Unverified  func(store.Activity) bool
}

// Render renders the Activity page within height lines.
func Render(width, height int, s PageState) string {
	muted := lipgloss.NewStyle().Foreground(styles.CMuted)
	scope := "all wallets"
	if !s.AllWallets {
		scope = helpers.ShortenAddr(s.Wallet)
	}
	lines := []string{styles.TitleStyle.Render("Activity") + muted.Render("  "+scope), ""}

	switch {
	case s.Err != "":
		return strings.Join(append(lines, lipgloss.NewStyle().Foreground(styles.CError).Render("⚠ "+s.Err)), "\n")
	case len(s.Rows) == 0 && s.Loading:
		return strings.Join(append(lines, muted.Render("Loading…")), "\n")
	case len(s.Rows) == 0:
		return strings.Join(append(lines, muted.Render("Nothing yet. Transactions you submit through this app are recorded here.")), "\n")
	}

	visible := max(1, height-5) // title, blank, header, blank, footer
	end := min(len(s.Rows), s.Offset+visible)
	lines = append(lines, muted.Render(fit(row("Time", "Network", "dApp", "Action", "Status", "Change"), width)))
	unverified := false
	for _, a := range s.Rows[min(s.Offset, end):end] {
		stale := s.Unverified(a)
		unverified = unverified || stale
		lines = append(lines, fit(renderRow(a, s, stale), width))
	}
	footer := fmt.Sprintf("%d–%d of %d", s.Offset+1, end, len(s.Rows))
	if unverified {
		footer += "   ? = unverified: its fork/dev node isn't connected or isn't answering"
	}
	return strings.Join(append(lines, "", muted.Render(fit(footer, width))), "\n")
}

func fit(s string, width int) string { return ansi.Truncate(s, max(1, width), "…") }

func row(time, network, dapp, action, status, change string) string {
	return pad(time, 13) + pad(network, 12) + pad(dapp, 15) + pad(action, 19) + pad(status, 11) + change
}

func pad(s string, w int) string {
	s = ansi.Truncate(s, w-1, "…")
	return s + strings.Repeat(" ", w-ansi.StringWidth(s))
}

func renderRow(a store.Activity, s PageState, unverified bool) string {
	color := styles.CWarn
	switch a.Status {
	case store.ActivityConfirmed:
		color = styles.CAccent
	case store.ActivityFailed:
		color = styles.CError
	}
	badge := Badge(a.Network.Kind)
	if unverified {
		badge += "?"
	}
	change := changes(a)
	tail := "  " + helpers.ShortenAddr(a.TxHash.Hex())
	if s.AllWallets {
		name := s.WalletNames[strings.ToLower(a.Wallet.Hex())]
		if name == "" {
			name = helpers.ShortenAddr(a.Wallet.Hex())
		}
		tail += "  " + name
	}
	return row(a.CreatedAt.Local().Format("Jan 02 15:04"), badge, a.Dapp, a.Action,
		lipgloss.NewStyle().Foreground(color).Render(a.Status),
		change+lipgloss.NewStyle().Foreground(styles.CMuted).Render(tail))
}

// changes lists what the wallet gained and lost, excluding gas.
func changes(a store.Activity) string {
	if a.Status == store.ActivityPending {
		return "—"
	}
	var parts []string
	if a.ETHDelta == nil {
		parts = append(parts, "— ETH")
	} else if a.ETHDelta.Sign() != 0 {
		parts = append(parts, FormatDelta(a.ETHDelta, 18)+" ETH")
	}
	for _, t := range a.Tokens {
		symbol := cleanSymbol(t.Symbol)
		if symbol == "" {
			symbol = helpers.ShortenAddr(t.Address)
		}
		delta, ok := new(big.Int).SetString(t.Delta, 10)
		if !ok || t.Decimals < 0 {
			parts = append(parts, "? "+symbol)
			continue
		}
		parts = append(parts, FormatDelta(delta, t.Decimals)+" "+symbol)
	}
	if len(parts) == 0 {
		return "no change"
	}
	return strings.Join(parts, "  ")
}

// cleanSymbol strips control characters: token symbols are set by whoever
// deployed the contract and would otherwise reach the terminal as escapes.
func cleanSymbol(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsGraphic(r) {
			return r
		}
		return -1
	}, s)
	return ansi.Truncate(s, 12, "…")
}

// FormatDelta renders a signed base-unit amount with up to 6 decimals.
func FormatDelta(v *big.Int, decimals int) string {
	sign := "+"
	if v.Sign() < 0 {
		sign = "-"
	}
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	q, r := new(big.Int).QuoRem(new(big.Int).Abs(v), unit, new(big.Int))
	frac := ""
	if decimals > 0 {
		frac = fmt.Sprintf("%0*s", decimals, r.String())
		frac = strings.TrimRight(frac[:min(6, len(frac))], "0")
	}
	whole := q.String()
	if whole == "0" && frac == "" && v.Sign() != 0 {
		return sign + "<0.000001"
	}
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if frac != "" {
		whole += "." + frac
	}
	return sign + whole
}
