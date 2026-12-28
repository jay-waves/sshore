package main

import (
	"errors"
	"fmt"
	"testing"
)

func TestScreenStartup(t *testing.T) {
	for _, name := range []string{"shell", "screen"} {
		parsed, err := cliCommands[name].parse([]string{"work", "-p", "2222", "--no-profile"}, name)
		if err != nil {
			t.Fatal(err)
		}
		o, err := shellOptions(parsed, selectedTask{})
		if err != nil {
			t.Fatal(err)
		}
		if o.command != "sh" || o.auditCommand != name || o.host != "work" || !o.noProfile || o.pin != (name == "screen") {
			t.Fatalf("%s startup: %+v", name, o)
		}
	}
	for _, flag := range []string{"-T", "--breakaway", "--ttl"} {
		if _, err := cliCommands["screen"].parse([]string{flag, "--", "echo"}, "screen"); err == nil {
			t.Errorf("screen accepted %s", flag)
		}
	}
}

func TestPlainRemoteShellGate(t *testing.T) {
	base := options{command: "sh", host: "work"}
	if !canPlainRemoteShell(base) {
		t.Fatal("a new interactive shell can fall back")
	}
	var client shellClient
	retry := clientTarget{options: base}
	client.reconnect(&retry)
	if canPlainRemoteShell(retry.options) {
		t.Fatal("reconnecting must never start a plain shell")
	}
	for _, changed := range []options{
		{command: "attach", host: "work"},
		{command: "sh", host: "work", pin: true},
		{command: "sh", host: "work", instance: 1},
		{command: "sh", host: "work", local: true},
		{command: "sh", host: "work", noLogin: true},
		{command: "shell", host: "work", noProfile: true},
	} {
		if canPlainRemoteShell(changed) {
			t.Fatalf("fallback allowed for %+v", changed)
		}
	}
	if !plainShellCause(fmt.Errorf("%w: old", errDialProtocol)) {
		t.Fatal("protocol mismatch should fall back")
	}
	if !plainShellCause(fmt.Errorf("wrapped: %w", errDialUnavailable)) {
		t.Fatal("missing service should fall back")
	}
	if plainShellCause(errors.New("ssh authentication failed")) {
		t.Fatal("authentication failure should stay an error")
	}
}

func TestGuestDialStaysOnLoopback(t *testing.T) {
	if !validDaemonAddress("127.0.0.1:1") {
		t.Fatal("rejected IPv4 loopback")
	}
	for _, address := range []string{"", "10.0.0.1:1", "172.22.0.2:22", "[::1]:1", "127.0.0.1"} {
		if validDaemonAddress(address) {
			t.Fatalf("accepted %q", address)
		}
	}
}
