//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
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

func nativeSSHCommand(t testing.TB, ctx context.Context, worker string) (*exec.Cmd, *testSSHD) {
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
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(key)
		if err != nil {
			t.Fatal(err)
		}
		trusted = signer.PublicKey()
		pass := []byte("test passphrase")
		block, err := sshio.MarshalIdentity(key, pass)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), fmt.Sprintf("key%d", i))
		if err := os.WriteFile(path, block, 0600); err != nil {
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
	cmd.Args = append(cmd.Args, "--managed", "--remote-root", "~", "--mount-point", "cancel")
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
	private, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	block, err := sshio.MarshalIdentity(private, nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(identity, block, 0600); err != nil {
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
	t.Run("root", func(t *testing.T) { testMountCLI(t, false, true, false) })
	t.Run("writable", func(t *testing.T) { testMountCLI(t, true, false, false) })
	t.Run("reconnect", func(t *testing.T) { testMountCLI(t, true, true, true) })
	t.Run("scopes", func(t *testing.T) { testMountCLI(t, true, true, false) })
}

func testMountCLI(t *testing.T, shared, readOnly, reconnect bool) {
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
	sessions := make(chan net.Conn, 2)
	exporter := filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker))
	go func() {
		serve := func() error {
			return server.serveExec("ssho-export", func(ch ssh.Channel, raw net.Conn) error {
				sessions <- raw
				return serveNativeExport(ctx, exporter, &nativeReadHandler{home: mountTestRemotePath(home)}, ch, raw)
			})
		}
		err := serve()
		if reconnect {
			err = serve()
		}
		done <- err
	}()
	args := []string{"mount", opts.Host, "-i", identity}
	if !reconnect {
		args = append(args, "--no-reconnect")
	}
	if readOnly {
		args = append(args, "--read-only")
	}
	args = append(args, opts.Args...)
	mount := func(root string) (string, string) {
		t.Helper()
		args[1] = opts.Host + root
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
		return id, point
	}
	kill := func(id string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, binary, "kill", id).CombinedOutput(); err != nil {
			t.Fatalf("unmount: %v %s", err, out)
		}
	}
	if shared {
		for _, dir := range []string{"a/child", "a/other", "b space", "hidden"} {
			path := filepath.Join(home, dir)
			if err := os.MkdirAll(path, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "file"), []byte(dir), 0600); err != nil {
				t.Fatal(err)
			}
		}
		first, child := mount(":~/a/child")
		root := filepath.Dir(filepath.Dir(child))
		check := func(dir string, visible bool) {
			t.Helper()
			data, err := os.ReadFile(filepath.Join(root, dir, "file"))
			if visible && (err != nil || string(data) != dir) || !visible && err == nil {
				t.Fatalf("visibility %s=%t: %q %v", dir, visible, data, err)
			}
		}
		check("a/child", true)
		check("a/other", false)
		check("hidden", false)
		args[1] = opts.Host + ":~/does-not-exist"
		if out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput(); err == nil {
			t.Fatalf("accepted missing grant: %s", out)
		}
		check("a/child", true)
		second, b := mount(":~/b space")
		if b != filepath.Join(root, "b space") {
			t.Fatalf("independent mount: %s vs %s", b, child)
		}
		check("b space", true)
		if err := os.WriteFile(filepath.Join(b, "created"), []byte("new"), 0600); (err == nil) == readOnly {
			t.Fatalf("write with read-only=%t: %v", readOnly, err)
		}
		if err := os.Mkdir(filepath.Join(root, "ungranted"), 0700); err == nil {
			t.Fatal("created a virtual sibling")
		}
		duplicate, again := mount(":~/b space")
		if duplicate == second || again != b {
			t.Fatalf("duplicate grant %s %s", duplicate, again)
		}
		kill(duplicate)
		check("b space", true)
		parent, _ := mount(":~/a")
		check("a/other", true)
		opened, err := os.Open(filepath.Join(root, "a", "other", "file"))
		if err != nil {
			t.Fatal(err)
		}
		var buf [8]byte
		if _, err := opened.ReadAt(buf[:1], 0); err != nil {
			opened.Close()
			t.Fatal(err)
		}
		kill(parent)
		n, readErr := opened.ReadAt(buf[:], 0)
		opened.Close()
		if readErr == nil || n != 0 {
			t.Fatal("read through a revoked handle")
		}
		check("a/other", false)
		check("a/child", true)
		kill(first)
		if reconnect {
			other, _ := mount(":~/a/other")
			(<-sessions).Close()
			select {
			case <-sessions:
			case <-ctx.Done():
				t.Fatal("mount did not reconnect")
			}
			for {
				if _, err := os.ReadFile(filepath.Join(b, "file")); err == nil {
					break
				}
				select {
				case <-time.After(50 * time.Millisecond):
				case <-ctx.Done():
					t.Fatal("lost surviving scope")
				}
			}
			check("a/child", false)
			check("a/other", true)
			kill(other)
		}
		check("a/child", false)
		check("b space", true)
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 1 || entries[0].Name() != "b space" {
			t.Fatalf("virtual directory %v: %v", entries, err)
		}
		kill(second)
	} else {
		id, point := mount("")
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
		kill(id)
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
