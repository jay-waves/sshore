//go:build linux && integration

package tests_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestLFCompactsDirectoriesAndReturnsTheAbsolutePath(t *testing.T) {
	binary := os.Getenv("SSHORE_TEST_OPENSSH")
	if binary == "" {
		t.Skip("requires a built Linux client")
	}
	root := t.TempDir()
	leaf := filepath.Join(root, "src", "main", "java")
	for _, dir := range []string{filepath.Join(leaf, "further"), filepath.Join(root, "target")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A hidden entry beside the next directory keeps that directory out of the chain.
	if err := os.WriteFile(filepath.Join(leaf, ".marker"), []byte("hidden"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// The shell captures stdout while the picker still owns the terminal on stderr.
	cmd := exec.CommandContext(ctx, "sh", "-c", `dir=$("$1" lf) && cd -- "$dir" && pwd > "$2"`, "sh", binary, filepath.Join(root, "picked"))
	cmd.Dir = root
	runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
		wait("\x1b[7m./", true)
		send("/src\r")
		wait("\x1b[7msrc/main/java/ ", true)
		// Enter in the browser leaves the selection in place. Move to its sibling and back.
		send("\rj")
		wait("\x1b[7mtarget/ ", true)
		send("kl")
		wait("\x1b[2;1H"+leaf+"\x1b[K", true)
		send("q")
	})
	requireFile(t, filepath.Join(root, "picked"), leaf+"\n")
}
