//go:build integration

package tests_test

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("SSHO_BREAKAWAY_FIXTURE") == "1" {
		fmt.Println("BREAKAWAY_OK")
		return
	}
	os.Exit(m.Run())
}

func TestWindowsBreakaway(t *testing.T) {
	t.Setenv("SSHO_BREAKAWAY_FIXTURE", "1")
	_, command := windowsClient(t)
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := command("sh", "--breakaway", "--", program).Output()
	if err != nil || string(out) != "BREAKAWAY_OK\r\n" && string(out) != "BREAKAWAY_OK\n" {
		t.Fatalf("breakaway command: %v, stdout %q", err, out)
	}
}
