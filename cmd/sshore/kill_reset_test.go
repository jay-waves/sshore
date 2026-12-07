package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResetRemovesStateAndLegacyConfigButKeepsLogs(t *testing.T) {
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
	sshoHome := filepath.Join(home, "ssho-home")
	t.Setenv("SSHO_HOME", sshoHome)

	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(sshoHome, "state")
	legacyRoot := filepath.Join(config, "ssho")
	logFile := filepath.Join(sshoHome, "logs", "client.log")
	userFile := filepath.Join(sshoHome, "user-data.txt")
	for _, file := range []string{
		filepath.Join(stateRoot, "old-state"), filepath.Join(legacyRoot, "old-state"), logFile, userFile,
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := prepareReset()
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.clear(); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{stateRoot, legacyRoot} {
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("previous ssho data remains at %s: %v", root, err)
		}
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Fatalf("reset removed logs: %v", err)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("reset removed data outside state: %v", err)
	}
}

func TestResetKeepsCustomHomeWhenItIsLegacyConfigDirectory(t *testing.T) {
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	} else {
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	}
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(config, "ssho")
	t.Setenv("SSHO_HOME", custom)
	stateFile := filepath.Join(custom, "state", "data")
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
	if paths.legacy != "" {
		t.Fatalf("reset would remove its own coordination directory: %s", paths.legacy)
	}
	if err := paths.clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("state remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(custom, "daemon")); err != nil {
		t.Fatalf("reset removed daemon coordination directory: %v", err)
	}
}
