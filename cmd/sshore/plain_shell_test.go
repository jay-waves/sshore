package main

import (
	"errors"
	"fmt"
	"testing"
)

func TestPlainRemoteShellGate(t *testing.T) {
	base := options{command: "sh", host: "work"}
	if !canPlainRemoteShell(base) {
		t.Fatal("a new interactive shell can fall back")
	}
	for _, changed := range []options{
		{command: "attach", host: "work"},
		{command: "sh", host: "work", pin: true},
		{command: "sh", host: "work", session: "build"},
		{command: "sh", host: "work", local: true},
		{command: "sh", host: "work", reconnecting: true},
		{command: "sh", host: "work", noLogin: true},
		{command: "shell", host: "work", noProfile: true},
	} {
		if canPlainRemoteShell(changed) {
			t.Fatalf("fallback allowed for %+v", changed)
		}
	}
	if !plainShellCause(fmt.Errorf("%w: old", errRemoteServiceProtocol)) {
		t.Fatal("release mismatch should fall back")
	}
	if !plainShellCause(fmt.Errorf("wrapped: %w", errRemoteServiceUnavailable)) {
		t.Fatal("missing service should fall back")
	}
	if plainShellCause(errors.New("ssh authentication failed")) {
		t.Fatal("authentication failure should stay an error")
	}
}

func TestGuestDialStaysOnLoopback(t *testing.T) {
	if err := guestDialTarget("127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"", "10.0.0.1:1", "172.22.0.2:22", "[::1]:1", "127.0.0.1"} {
		if err := guestDialTarget(address); err == nil {
			t.Fatalf("accepted %q", address)
		}
	}
}
