package main

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestIsStrayMouseSeqKey(t *testing.T) {
	cases := map[string]bool{
		"\x1b[<35;238;1M":         true,
		"[<35;238;1M":             true,
		"<35;238;1M":              true,
		"35;238;1m":               true,
		"[<35;12;4M[<35;13;4M":    true,
		"[<35;23":                 true,
		"a":                       false,
		"0x02f8":                  false,
		"1;2":                     false,
		"0xf86c808504a817c800825": false,
	}
	for in, want := range cases {
		km := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(in)}
		if got := isStrayMouseSeqKey(km); got != want {
			t.Errorf("%q: got %v, want %v", in, got, want)
		}
	}
	pasted := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("[<35;238;1M"), Paste: true}
	if isStrayMouseSeqKey(pasted) {
		t.Error("bracketed paste must never be dropped")
	}
}
