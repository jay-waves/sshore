package main

import "testing"

func TestShellHistory(t *testing.T) {
	root := t.TempDir()
	var h historyStore
	shell := Shell{Instance: 17, Host: "node", Route: &Connection{Host: "node"}}
	h.observe(shell)
	shell.Route = nil
	shell.ProgramLine = "private command"
	h.refresh(hostShells{Host: "node", Shells: []Shell{shell}})
	if err := h.save(root); err != nil {
		t.Fatal(err)
	}
	var saved History
	if err := saved.load(root); err != nil {
		t.Fatal(err)
	}
	if len(saved.Observed) != 1 || saved.Observed[0].Route == nil || saved.Observed[0].ProgramLine != "" {
		t.Fatalf("unexpected history: %+v", saved)
	}
}

func TestHistoryBound(t *testing.T) {
	var h historyStore
	for i := 1; i <= 160; i++ {
		h.observe(Shell{Instance: TaskID(i)})
	}
	if len(h.Observed) != 128 || h.Observed[0].Instance != 160 || h.Observed[127].Instance != 33 {
		t.Fatal("history should retain the newest shells")
	}
}
