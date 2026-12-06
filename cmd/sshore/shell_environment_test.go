package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestDaemonChildEnvironmentReplacesInheritedHome(t *testing.T) {
	got := daemonChildEnvironment([]string{
		"SSHO_HOME=stale", "SSHO_STATE_DIR=legacy", "KEEP=value",
	}, "/home/user/.ssho")
	want := []string{"KEEP=value", "SSHO_HOME=/home/user/.ssho"}
	if !slices.Equal(got, want) {
		t.Fatalf("daemon child environment = %q, want %q", got, want)
	}
}

func TestConfiguredStateRootUsesApplicationHome(t *testing.T) {
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), "ssho"))
	root, err := configuredStateRoot(daemonRecord{})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(os.Getenv("SSHO_HOME"), "state")
	if root != want {
		t.Fatalf("state root = %q, want %q", root, want)
	}
}

func TestConfiguredStateRootDefaultsUnderUserHome(t *testing.T) {
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	t.Setenv("SSHO_HOME", "")
	root, err := configuredStateRoot(daemonRecord{})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".ssho", "state")
	if root != want {
		t.Fatalf("default state root = %q, want %q", root, want)
	}
}
