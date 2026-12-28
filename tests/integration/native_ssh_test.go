//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"golang.org/x/crypto/ssh"
)

func nativeSSHCommand(t *testing.T, ctx context.Context, worker string) (*exec.Cmd, *testSSHD) {
	t.Helper()
	config := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, secret []byte) (*ssh.Permissions, error) {
		if !bytes.Equal(secret, []byte("test")) {
			return nil, fmt.Errorf("unexpected password")
		}
		return nil, nil
	}}
	server := newSSHD(t, config, nil)
	pin := fmt.Sprintf("%x", sha256.Sum256(server.host.Marshal()))
	cmd := exec.CommandContext(ctx, worker, "--ssh-host", "127.0.0.1", "--ssh-port", fmt.Sprint(server.Addr().(*net.TCPAddr).Port),
		"--user", "test", "--auth", "password", "--secret-stdin", "--host-key-sha256", pin)
	return cmd, server
}

func TestNativeMountKeys(t *testing.T) {
	probe := os.Getenv("SSHO_MOUNT_PROBE")
	if probe == "" {
		t.Skip("set SSHO_MOUNT_PROBE")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd, server := nativeSSHCommand(t, ctx, probe)
	for i, arg := range cmd.Args {
		if arg == "password" {
			cmd.Args[i] = "publickey"
		}
	}
	server.PasswordCallback = nil
	// The build tree may be on a volume without Windows ACL support.
	if runtime.GOOS == "windows" {
		cache, err := os.UserCacheDir()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMP", cache)
	}
	var identities []string
	var trusted ssh.PublicKey
	for i := range 2 {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(key)
		if err != nil {
			t.Fatal(err)
		}
		trusted = signer.PublicKey()
		pass := []byte("test passphrase")
		block, err := ssh.MarshalPrivateKeyWithPassphrase(key, "", pass)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), fmt.Sprintf("key%d", i))
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
		setSSHFileMode(t, path, 0600)
		raw, err := sshio.NativeIdentity(path, func() ([]byte, error) { return pass, nil })
		if err != nil {
			t.Fatal(err)
		}
		identities = append(identities, base64.StdEncoding.EncodeToString(raw))
	}
	server.PublicKeyCallback = func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(key.Marshal(), trusted.Marshal()) {
			return nil, fmt.Errorf("wrong identity")
		}
		return nil, nil
	}
	cmd.Args = append(cmd.Args, "--host-key-algorithms", "ssh-ed25519", "--managed", "--remote-root", "~", "--mount-point", "cancel")
	cmd.Stdin = strings.NewReader(strings.Join(identities, " ") + "\ncancel\n")
	done := make(chan error, 1)
	root := mountTestRemotePath(t.TempDir())
	go func() {
		var err error
		for range identities {
			err = serveNativeProbe(ctx, filepath.Join(filepath.Dir(probe), "ssho-export"+filepath.Ext(probe)), server, &nativeReadHandler{home: root})
			if err == nil {
				break
			}
		}
		done <- err
	}()
	output, err := cmd.CombinedOutput()
	server.Close()
	if serverErr := <-done; err == nil || serverErr != nil || !bytes.Contains(output, []byte("prepare ")) {
		t.Fatalf("key authentication: worker %v server %v: %s", err, serverErr, output)
	}
}

func cliIdentity(t *testing.T) (string, ssh.PublicKey) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(identity, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	setSSHFileMode(t, identity, 0600)
	return identity, signer.PublicKey()
}

func isolatedCLI(t *testing.T) string {
	t.Helper()
	binary := integrationClient(t)
	t.Setenv("SSHO_ID", "")
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), "state"))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		stop := exec.CommandContext(ctx, binary, "kill", "--all")
		stop.Stdin = strings.NewReader("y\n")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Errorf("stop test daemon: %v %s", err, out)
		}
	})
	return binary
}

// Reject the offered key before a mount or packet capture can start.
func TestNativeCLIFailedLogin(t *testing.T) {
	identity, key := cliIdentity(t)
	for _, op := range []string{"tunnel", "mount"} {
		t.Run(op, func(t *testing.T) {
			binary := isolatedCLI(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var offered atomic.Bool
			server := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, offeredKey ssh.PublicKey) (*ssh.Permissions, error) {
				if bytes.Equal(offeredKey.Marshal(), key.Marshal()) {
					offered.Store(true)
				}
				return nil, fmt.Errorf("login rejected")
			}}
			sshd := newSSHD(t, server, nil)
			go sshd.serveLogin()
			opts := sshd.options(t)
			args := append([]string{op, opts.Host, "--no-reconnect", "-i", identity}, opts.Args...)
			out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
			if err == nil || ctx.Err() != nil || !offered.Load() {
				t.Fatalf("expected rejected public key, offered=%v: %v, %s", offered.Load(), err, out)
			}
			listing, err := exec.CommandContext(ctx, binary, "pslist").CombinedOutput()
			if err != nil || strings.Contains(string(listing), op) {
				t.Fatalf("tasks after failed login: %v, %s", err, listing)
			}
		})
	}
}

// TestMountCLI exercises the client, daemon, real mount and export over one SSH session.
func TestMountCLI(t *testing.T) {
	worker := os.Getenv("SSHO_TEST_MOUNT")
	if worker == "" {
		t.Skip("requires the filesystem integration suite")
	}
	home := t.TempDir()
	if runtime.GOOS == "linux" {
		t.Setenv("HOME", t.TempDir())
	}
	binary := isolatedCLI(t)
	identity, key := cliIdentity(t)
	server := newSSHD(t, &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(offered.Marshal(), key.Marshal()) {
			return nil, fmt.Errorf("unexpected key")
		}
		return nil, nil
	}}, nil)
	opts := server.options(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if err := os.WriteFile(filepath.Join(home, "marker"), []byte("mounted"), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- serveNativeProbe(ctx, filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker)), server, &nativeReadHandler{home: mountTestRemotePath(home)})
	}()
	args := append([]string{"mount", opts.Host, "--read-only", "--no-reconnect", "-i", identity}, opts.Args...)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "SSHO_PWSH_MOUNT=1")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("mount: %v %s", err, out)
	}
	_, detail, _ := strings.Cut(string(out), "Started mount/")
	id, _, found := strings.Cut(detail, ":")
	_, point, tagged := strings.Cut(strings.TrimSpace(string(out)), "ssho:cd:")
	if !found || id == "" || !tagged || !filepath.IsAbs(point) {
		t.Fatalf("mount handoff: %q", out)
	}
	relative := home
	if runtime.GOOS == "windows" {
		volume := filepath.VolumeName(home)
		drive := strings.ToLower(strings.TrimSuffix(volume, ":"))
		entries, err := os.ReadDir(point)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			return entry.IsDir() && entry.Name() == drive
		}) {
			t.Errorf("missing drive %q in %v", drive, entries)
		}
		relative = filepath.Join(drive, strings.TrimPrefix(home, volume))
	}
	marker := filepath.Join(point, relative, "marker")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "mounted" {
		t.Fatalf("read %s: %q %v", marker, data, err)
	}
	if out, err := exec.CommandContext(ctx, binary, "kill", id).CombinedOutput(); err != nil {
		t.Fatalf("unmount: %v %s", err, out)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
