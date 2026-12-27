package poolparty

import (
	"math/big"
	"strings"

	"charm-wallet-tui/helpers"
	"charm-wallet-tui/styles"

	"github.com/charmbracelet/lipgloss"
)

// Nav renders the Pool Party page's bottom key bar.
func Nav(width int) string {
	left := strings.Join([]string{
		styles.Key("Tab/←/→") + " select",
		styles.Key("Enter") + " open",
		styles.Key("r") + " reload",
		styles.Key("Esc") + " back",
		styles.Key("l") + " logger",
	}, "   ")
	return styles.NavStyle.Width(width).Render(left)
}

// PageState is everything Render needs from the model.
type PageState struct {
	Description string
	Owner       string
	Loading     bool
	Err         string
	Loaded      bool
	State       helpers.PoolPartyState
	Focused     int // 0=Deposit, 1=Withdraw
	HoveredID   string
}

// MainGeometry reports hit-test rectangles for the Deposit and Withdraw
// buttons, relative to Render's returned string (row/col 0 = top-left).
type MainGeometry struct {
	ButtonsY               int
	DepositX1, DepositX2   int
	WithdrawX1, WithdrawX2 int
}

// FormatAmount renders wei (18 decimals) with up to 6 fractional digits.
func FormatAmount(wei *big.Int) string {
	if wei == nil {
		return "—"
	}
	q, r := new(big.Int).QuoRem(wei, big.NewInt(1e18), new(big.Int))
	frac := r.String()
	frac = strings.Repeat("0", 18-len(frac)) + frac
	frac = strings.TrimRight(frac[:6], "0")
	whole := q.String()
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if frac == "" {
		return whole
	}
	return whole + "." + frac
}

// Render renders the Pool Party page.
func Render(width int, s PageState) (string, MainGeometry) {
	containerWidth := helpers.Min(80, width-4)
	center := func(c lipgloss.Color) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(c).Align(lipgloss.Center).Width(containerWidth)
	}

	subtitle := "[Devnet localhost:8546]"
	if s.State.Deployed {
		subtitle = helpers.ShortenAddr(s.State.Vault.Hex()) + "  " + subtitle
	}
	parts := []string{
		center(styles.CAccent2).Bold(true).Render("🌊  Pool Party"),
		center(styles.CMuted).Render(subtitle),
		"",
	}
	if s.Description != "" {
		paras := strings.Split(s.Description, "\n\n")
		parts = append(parts, center(styles.CAccent2).Render(paras[0]))
		for _, p := range paras[1:] {
			parts = append(parts, center(styles.CMuted).Render(p))
		}
		parts = append(parts, "")
	}

	label := lipgloss.NewStyle().Foreground(styles.CMuted)
	value := lipgloss.NewStyle().Foreground(styles.CAccent).Bold(true)
	muted := lipgloss.NewStyle().Foreground(styles.CMuted)

	var body string
	switch {
	case s.Owner == "":
		body = muted.Render("No wallet selected.")
	case s.Loading && !s.Loaded:
		body = muted.Render("Loading…")
	case s.Err != "":
		body = lipgloss.NewStyle().Foreground(styles.CError).Render("⚠ " + s.Err)
	case !s.State.Deployed && s.State.LocalFork:
		body = lipgloss.NewStyle().Foreground(styles.CWarn).Render(
			"No Pool Party vault is deployed on this fork.\nRun npm run pool-party:deploy in v4-pool-party, then press r.")
	case !s.State.Deployed:
		body = lipgloss.NewStyle().Foreground(styles.CWarn).Render(
			"Pool Party is not deployed on the active RPC.\nSwitch the active RPC to http://localhost:8546 in Settings.")
	default:
		body = strings.Join([]string{
			label.Render("Address     ") + lipgloss.NewStyle().Foreground(styles.CText).Render(helpers.ShortenAddr(s.Owner)),
			label.Render("AP balance  ") + value.Render(FormatAmount(s.State.APBalance)+" AP"),
			label.Render("AP value    ") + lipgloss.NewStyle().Foreground(styles.CText).Render("≈ "+FormatAmount(s.State.APValueWei)+" ETH"),
			label.Render("Wallet ETH  ") + lipgloss.NewStyle().Foreground(styles.CText).Render(FormatAmount(s.State.ETHBalance)+" ETH"),
		}, "\n")
	}
	box := lipgloss.NewStyle().
		Width(containerWidth-4).
		Padding(0, 2).
		BorderStyle(lipgloss.RoundedBorder()).
		BorderForeground(styles.CBorder).
		Render(body)
	parts = append(parts, box, "")

	btn := func(text, id string, focused bool) string {
		st := styles.ButtonNormal
		if focused || s.HoveredID == id {
			st = styles.ButtonActive
		}
		return st.Render(text)
	}
	dep := btn("Deposit ETH", "poolParty.deposit", s.Focused == 0)
	wd := btn("Withdraw", "poolParty.withdraw", s.Focused == 1)
	gap := "    "
	buttons := dep + gap + wd
	buttonsIdx := len(parts)
	parts = append(parts, buttons)

	content := lipgloss.JoinVertical(lipgloss.Center, parts...)
	rendered := lipgloss.NewStyle().Width(width).Align(lipgloss.Center).Render(content)

	maxW := 0
	for _, p := range parts {
		if w := lipgloss.Width(p); w > maxW {
			maxW = w
		}
	}
	y := 0
	for i := 0; i < buttonsIdx; i++ {
		y += lipgloss.Height(parts[i])
	}
	x := helpers.Max(0, (width-maxW)/2) + (maxW-lipgloss.Width(buttons))/2
	geo := MainGeometry{
		ButtonsY:   y,
		DepositX1:  x,
		DepositX2:  x + lipgloss.Width(dep),
		WithdrawX1: x + lipgloss.Width(dep) + len(gap),
	}
	geo.WithdrawX2 = geo.WithdrawX1 + lipgloss.Width(wd)
	return rendered, geo
}

// PopupGeometry reports screen-space hit-test rectangles for RenderPopup.
type PopupGeometry struct {
	InputY, InputX1, InputX2    int
	MaxY, MaxX1, MaxX2          int // zero-width when there is no Max button
	SubmitY, SubmitX1, SubmitX2 int
}

// RenderPopup renders the deposit/withdraw amount form as a centered overlay.
// formFocused: 0=input, 1=Max (withdraw only), 2=submit.
func RenderPopup(width, height int, withdraw bool, inputView, available, inputErr string, formFocused int, hoveredID string) (string, PopupGeometry) {
	const popupWidth = 58
	inner := popupWidth - 8

	title, prompt, unit, submitText := "🌊  Deposit ETH", "Amount of ETH to deposit:", "ETH", "Deposit"
	if withdraw {
		title, prompt, unit, submitText = "🌊  Withdraw", "Amount of AP to redeem for ETH:", "AP", "Withdraw"
	}

	inputStyle := styles.CardNormal.Width(popupWidth-12).Padding(0, 1)
	if formFocused == 0 {
		inputStyle = styles.CardFocused.Width(popupWidth-12).Padding(0, 1)
	}
	inputBox := inputStyle.Render(inputView)

	btn := func(text, id string, focused bool) string {
		st := styles.ButtonNormal
		if focused || hoveredID == id {
			st = styles.ButtonActive
		}
		return st.Render(text)
	}

	parts := []string{
		lipgloss.NewStyle().Foreground(styles.CAccent2).Bold(true).Align(lipgloss.Center).Width(inner).Render(title),
		"",
		lipgloss.NewStyle().Foreground(styles.CText).Width(inner).Render(prompt),
		lipgloss.NewStyle().Foreground(styles.CMuted).Width(inner).Render("Available: " + available + " " + unit),
		"",
	}
	inputIdx := len(parts)
	parts = append(parts, inputBox)
	if inputErr != "" {
		parts = append(parts, lipgloss.NewStyle().Foreground(styles.CError).Render("⚠ "+inputErr))
	}
	parts = append(parts, "")

	var maxBtn string
	maxIdx := -1
	if withdraw {
		maxBtn = btn("Max", "poolPartyPopup.max", formFocused == 1)
		maxIdx = len(parts)
		parts = append(parts, maxBtn, "")
	}
	submitBtn := btn(submitText, "poolPartyPopup.submit", formFocused == 2)
	submitIdx := len(parts)
	parts = append(parts, submitBtn, "")
	parts = append(parts, lipgloss.NewStyle().Foreground(styles.CMuted).Align(lipgloss.Center).Width(inner).
		Render("Tab/↑↓ move • Enter select • Esc cancel"))

	box := lipgloss.NewStyle().
		Width(popupWidth).
		Padding(1, 4).
		BorderStyle(lipgloss.RoundedBorder()).
		BorderForeground(styles.CBorder).
		Background(styles.CPanel).
		Render(lipgloss.JoinVertical(lipgloss.Center, parts...))

	maxW := 0
	for _, p := range parts {
		if w := lipgloss.Width(p); w > maxW {
			maxW = w
		}
	}
	rowY := func(idx int) int {
		y := 0
		for i := 0; i < idx; i++ {
			y += lipgloss.Height(parts[i])
		}
		return y
	}
	colX := func(s string) int { return (maxW - lipgloss.Width(s)) / 2 }
	startX := (width - lipgloss.Width(box)) / 2
	startY := (height - lipgloss.Height(box)) / 2
	left := startX + 1 + 4
	top := startY + 1 + 1

	geo := PopupGeometry{
		InputY: top + rowY(inputIdx), InputX1: left + colX(inputBox), InputX2: left + colX(inputBox) + lipgloss.Width(inputBox),
		SubmitY: top + rowY(submitIdx), SubmitX1: left + colX(submitBtn), SubmitX2: left + colX(submitBtn) + lipgloss.Width(submitBtn),
	}
	if maxIdx >= 0 {
		geo.MaxY = top + rowY(maxIdx)
		geo.MaxX1 = left + colX(maxBtn)
		geo.MaxX2 = geo.MaxX1 + lipgloss.Width(maxBtn)
	}

	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, box), geo
}
