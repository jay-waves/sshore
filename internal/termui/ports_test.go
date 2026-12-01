package termui

import (
	"slices"
	"testing"

	"github.com/jay-waves/sshore/internal/ports"
)

func TestPortProcessSortKeepsPortOrderForTies(t *testing.T) {
	rows := []ports.Listener{
		{Port: 22, Process: "sshd"},
		{Port: 53},
		{Port: 80, Process: "Caddy"},
		{Port: 443, Process: "caddy"},
		{Port: 5432, Process: "postgres"},
	}
	slices.SortStableFunc(rows, comparePortProcess)
	var got []uint32
	for _, row := range rows {
		got = append(got, row.Port)
	}
	if want := []uint32{80, 443, 5432, 22, 53}; !slices.Equal(got, want) {
		t.Fatalf("process-sorted ports = %v, want %v", got, want)
	}
}
