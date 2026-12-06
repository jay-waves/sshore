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
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	legacyState := filepath.Join(config, "ssho")
	legacyCache := filepath.Join(cache, "ssho")
	if runtime.GOOS == "windows" {
		legacyCache = filepath.Join(legacyCache, "releases")
	}
	for _, path := range []string{
		filepath.Join(legacyState, "old-state"), filepath.Join(legacyCache, "old-cache"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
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
	for _, path := range []string{
		filepath.Join(legacyState, "old-state"), filepath.Join(legacyCache, "old-cache"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("previous default data remains at %s: %v", path, err)
		}
	}
}
