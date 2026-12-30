package termui

import (
	"strings"
	"testing"
)

func TestStatusStyleFiltering(t *testing.T) {
	const input = "\x1b[1;36mheader\x1b[m \x1b[2J \x1b]0;title\a"
	plain := CleanText(input)
	if strings.ContainsRune(plain, '\x1b') || !strings.Contains(plain, "header") {
		t.Fatalf("plain: %q", plain)
	}
	styled := Render(true, Accent, plain)
	if strings.Contains(styled, "\x1b[2J") || strings.Contains(styled, "\x1b]") || strings.ContainsRune(styled, '\a') || !strings.Contains(styled, "header") {
		t.Fatalf("unsafe status: %q", styled)
	}
}
