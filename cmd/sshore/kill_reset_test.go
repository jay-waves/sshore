package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResetClearsPreviousDefaultRoots(t *testing.T) {
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	} else {
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	}
	t.Setenv("SSHO_HOME", "")

	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	legacyState := filepath.Join(config, "ssho")
	stateFile := filepath.Join(legacyState, "old-state")
	if err := os.MkdirAll(filepath.Dir(stateFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	paths, err := prepareReset()
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("previous default state remains at %s: %v", stateFile, err)
	}
}
