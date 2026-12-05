//go:build integration && linux

package tests_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	bolt "go.etcd.io/bbolt"
	cryptossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/sys/unix"
)

func TestOpenSSH(t *testing.T) {
	binary := os.Getenv("SSHORE_TEST_OPENSSH")
	if binary == "" {
		t.Skip("run in the disposable Alpine OpenSSH fixture")
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Dir(binary)
	startup, cancelStartup := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancelStartup()
	for {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:2222", time.Second)
		if err == nil {
			conn.Close()
			break
		}
		select {
		case <-startup.Done():
			t.Fatal("sshd did not start:", err)
		case <-time.After(50 * time.Millisecond):
		}
	}

	cancelStartup()

	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nexit 97\n"), 0700); err != nil {
		t.Fatal(err)
	}
	host := "fixture-alias"
	config := filepath.Join(dir, "ssh_config")
	if err := os.WriteFile(config, []byte(fmt.Sprintf(`Host fixture-alias inventory-host
    HostName 127.0.0.1
    User sshore-fixture
    IdentityFile %q
    StrictHostKeyChecking yes
    UserKnownHostsFile %q
    Ciphers ^aes128-ctr
    PreferredAuthentications gssapi-with-mic,publickey,password
Match final all
    Port 2222
    GSSAPIAuthentication yes
`, filepath.Join(fixture, "identity"), filepath.Join(fixture, "known_hosts"))), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := []string{"--ssh", "-F", config}
	command := func(ctx context.Context, args ...string) *exec.Cmd {
		for i, arg := range args {
			if arg == "--" {
				withSSH := append(append([]string{}, args[:i]...), ssh...)
				return exec.CommandContext(ctx, binary, append(withSSH, args[i:]...)...)
			}
		}
		return exec.CommandContext(ctx, binary, append(args, ssh...)...)
	}
	run := func(t *testing.T, ctx context.Context, args ...string) string {
		t.Helper()
		out, err := command(ctx, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	deploymentRoot := func(t *testing.T) string {
		t.Helper()
		account, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		id, err := os.ReadFile(filepath.Join(account.HomeDir, ".sshore", "deployment-id"))
		if err != nil {
			t.Fatal(err)
		}
		return ".sshore/clients/" + string(id)
	}
	remoteCLI := func(t *testing.T, ctx context.Context, args ...string) string {
		t.Helper()
		program := deploymentRoot(t) + "/0.0.0/sshore"
		return run(t, ctx, append([]string{"go", host, "--", program}, args...)...)
	}
	remoteCheck := func(t *testing.T, ctx context.Context) func(string) {
		t.Helper()
		key, err := os.ReadFile(filepath.Join(fixture, "identity"))
		if err != nil {
			t.Fatal(err)
		}
		signer, err := cryptossh.ParsePrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		hostKey, err := knownhosts.New(filepath.Join(fixture, "known_hosts"))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := cryptossh.Dial("tcp", "127.0.0.1:2222", &cryptossh.ClientConfig{
			User: "sshore-fixture", Auth: []cryptossh.AuthMethod{cryptossh.PublicKeys(signer)},
			HostKeyCallback: hostKey, Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		stopRaw := context.AfterFunc(ctx, func() { _ = raw.Close() })
		t.Cleanup(func() {
			stopRaw()
			_ = raw.Close()
		})
		// Inspect the files without letting sshore redeploy them.
		return func(script string) {
			t.Helper()
			session, err := raw.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if out, err := session.CombinedOutput(script); err != nil {
				t.Fatalf("check remote deployments: %v\n%s", err, out)
			}
		}
	}
	local := func(t *testing.T, ctx context.Context, args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}
	type resourceRef struct {
		ID, Identity string
		ShortID      string
	}
	findResource := func(t *testing.T, out []byte, id string) resourceRef {
		t.Helper()
		kind, name, _ := strings.Cut(id, "/")
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && (fields[1] == "("+name+")" || fields[0] == name && fields[1] == kind) {
				return resourceRef{ID: id, Identity: fields[0], ShortID: fields[0]}
			}
		}
		return resourceRef{}
	}
	normalizeTree := func(tree string) string {
		return strings.NewReplacer("├── ", "    ", "╰── ", "    ", "│   ", "    ").Replace(tree)
	}
	assertInventory := func(t *testing.T, ctx context.Context, id string, present bool) {
		t.Helper()
		_, name, _ := strings.Cut(id, "/")
		list, tree := local(t, ctx, "list"), local(t, ctx, "ps")
		// The tree prints a generated task name as its ID without parentheses.
		inTree := strings.Contains(string(tree), " ("+name+")") ||
			slices.Contains(strings.Fields(string(tree)), id)
		if listed := findResource(t, list, id).Identity != ""; listed != present || inTree != present {
			t.Fatalf("task %s present=%v, list:\n%s\nps:\n%s", id, present, list, tree)
		}
	}
	// Each sequential scenario owns its deadline. A hung terminal cannot
	// consume the time available to its siblings.
	scenario := func(name string, exercise func(*testing.T, context.Context)) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			exercise(t, ctx)
		})
	}
	scenario("keygen writes a matching pair and preserves it on retry", func(t *testing.T, ctx context.Context) {
		target := filepath.Join(t.TempDir(), "id_ed25519")
		generate := func() ([]byte, error) {
			return exec.CommandContext(t.Context(), binary, "keygen", target).CombinedOutput()
		}
		out, err := runTerminal(t, ctx, exec.CommandContext(ctx, binary, "keygen", target), func(send func(string), wait terminalWait) {
			wait("Passphrase (Enter for none):", true)
			send("\r")
			wait("[SHA256]")
		})
		if err != nil {
			t.Fatalf("keygen: %v\n%s", err, out)
		}
		read := func(name string) []byte {
			t.Helper()
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		private, public := read(target), read(target+".pub")
		signer, err := cryptossh.ParsePrivateKey(private)
		if err != nil {
			t.Fatal(err)
		}
		if signer.PublicKey().Type() != cryptossh.KeyAlgoED25519 || !bytes.Equal(cryptossh.MarshalAuthorizedKey(signer.PublicKey()), public) {
			t.Fatal("generated files are not a matching Ed25519 key pair")
		}
		if _, err := generate(); err == nil {
			t.Fatal("keygen accepted an existing target")
		}
		if !bytes.Equal(private, read(target)) || !bytes.Equal(public, read(target+".pub")) {
			t.Fatal("keygen changed existing key files")
		}
	})

	scenario("copy reports deployment and transfer progress and preserves destinations", func(t *testing.T, ctx context.Context) {
		src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "download")
		const payload = "file from the client\n"
		if err := os.WriteFile(src, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		remote := host + ":integration-copy"
		countDeployments := func() int {
			t.Helper()
			log, err := os.ReadFile(filepath.Join(fixture, "sshd.log"))
			if err != nil {
				t.Fatal(err)
			}
			return bytes.Count(log, []byte("Starting session: subsystem 'sftp'"))
		}
		first := countDeployments()
		runOpenSSHTerminal(t, ctx, command(ctx, "cp", src, remote), func(_ func(string), wait terminalWait) {
			wait("Deploy server 0.0.0 to "+host, true)
			wait("Upload source", true)
			wait("Copied ")
		})
		if got := countDeployments(); got != first+1 {
			t.Fatalf("first copy opened %d SFTP subsystems, want one", got-first)
		}
		warm := command(ctx, "cp", remote, dst, "-v")
		warm.Dir = dir
		if out, err := warm.CombinedOutput(); err != nil || !strings.Contains(string(out), "Negotiated kex=") {
			t.Fatalf("warm copy from another directory: %v\n%s", err, out)
		}
		requireFile(t, dst, payload)
		stdout := command(ctx, "cp", remote, ":-")
		if out, err := stdout.Output(); err != nil || string(out) != payload {
			t.Fatalf("copy to stdout returned %q, %v", out, err)
		}
		colonPath := command(ctx, "cp", remote, ":./::report")
		colonPath.Dir = dir
		if out, err := colonPath.CombinedOutput(); err != nil {
			t.Fatalf("copy to a colon-prefixed local filename: %v\n%s", err, out)
		}
		requireFile(t, filepath.Join(dir, "::report"), payload)
		if got := countDeployments(); got != first+1 {
			t.Fatalf("warm copy reopened deployment SFTP, count %d", got-first)
		}
		var streamed bytes.Buffer
		stream := command(ctx, "cp", remote, ":-")
		stream.Stdout = &streamed
		transcript, err := runTerminal(t, ctx, stream, func(_ func(string), wait terminalWait) {
			wait("Download integration-copy", true)
		})
		if err != nil || streamed.String() != payload || strings.Contains(transcript, "Deploy server") {
			t.Fatalf("warm streaming copy: %v, stdout %q\n%s", err, &streamed, transcript)
		}
		input, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer input.Close()
		defer writer.Close()
		stdinPayload := strings.Repeat("x", 4<<10)
		stdinCopy := command(ctx, "cp", ":-", host+":integration-stdin")
		stdinCopy.Stdin = input
		stdinCopy.SysProcAttr = &syscall.SysProcAttr{Ctty: 2} // stderr is the terminal; stdin is a pipe.
		runOpenSSHTerminal(t, ctx, stdinCopy, func(_ func(string), wait terminalWait) {
			wait("Upload integration-stdin", true)
			if _, err := io.WriteString(writer, stdinPayload); err != nil {
				t.Fatal(err)
			}
			// Keep stdin open until the byte count is visible during the transfer.
			wait("4.0 KiB", true)
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
		})
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "cat integration-stdin"); got != stdinPayload {
			t.Fatalf("streamed upload stored %d bytes, want %d", len(got), len(stdinPayload))
		}
		// Move the deployed binary aside without touching its state. A cached
		// exec path must open SFTP to recover it and relay progress to the shell frontend.
		run(t, ctx, "go", host, "--", "sh", "-c", `for file in .sshore/clients/*/0.0.0/sshore; do mv "$file" "$file.fixture"; done`)
		shell := command(ctx, "sh", host, "--name", "copy-recovery", "--no-profile")
		runOpenSSHTerminal(t, ctx, shell, func(send func(string), wait terminalWait) {
			wait("Deploy server 0.0.0 to "+host, true)
			wait("Connected " + host + ":copy-recovery")
			send("exit\n")
			wait("Exited " + host + ":copy-recovery")
		})
		repaired := filepath.Join(dir, "repaired-copy")
		run(t, ctx, "cp", remote, repaired)
		requireFile(t, repaired, payload)
		if got := countDeployments(); got != first+2 {
			t.Fatalf("recovery opened %d SFTP subsystems, want one more", got-first)
		}
		if err := os.WriteFile(src, []byte("replacement"), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := command(ctx, "cp", src, remote).CombinedOutput(); err == nil || !strings.Contains(string(out), "already exists") {
			t.Fatalf("copy over existing remote file: %v\n%s", err, out)
		}
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "cat integration-copy"); got != payload {
			t.Fatalf("upload changed the existing file: %q", got)
		}

	})

	scenario("ssh trust and configuration", func(t *testing.T, ctx context.Context) {
		cmd := command(ctx, "go", "-p", "2222", "-i", filepath.Join(fixture, "identity"), host, "--", "printf", "<%s>", "a b.txt", "", "--help")
		if got, err := cmd.Output(); err != nil || string(got) != "<a b.txt><><--help>" {
			t.Fatalf("program arguments: %q (%v)", got, err)
		}
		wrongKey, err := os.ReadFile(filepath.Join(fixture, "identity.pub"))
		if err != nil {
			t.Fatal(err)
		}
		knownHosts := filepath.Join(dir, "wrong-known-hosts")
		if err := os.WriteFile(knownHosts, append([]byte("[127.0.0.1]:2222 "), wrongKey...), 0600); err != nil {
			t.Fatal(err)
		}
		untrusted := exec.CommandContext(ctx, binary, "go", host, "-F", config, "--ssh", "-o", "UserKnownHostsFile="+knownHosts,
			"--", "printf", "unexpected")
		if out, err := untrusted.CombinedOutput(); err == nil || !strings.Contains(string(out), "key mismatch") || strings.Contains(string(out), "unexpected") {
			t.Fatalf("untrusted host: %s (%v)", out, err)
		}
		var warning bytes.Buffer
		forwarding := exec.CommandContext(ctx, binary, "go", host, "--ssh", "-L18889:localhost:18890", "-F", config, "--", "printf", "forwarding-check")
		forwarding.Stderr = &warning
		output, err := forwarding.Output()
		if err != nil || string(output) != "forwarding-check" || strings.Count(warning.String(), "WARNING: Ignoring SSH forwarding rules") != 1 {
			t.Fatalf("ignored forwarding: stdout %q, stderr %q, error %v", output, warning.String(), err)
		}
	})
	scenario("SSH verbosity reports the connection and authentication on stderr", func(t *testing.T, ctx context.Context) {
		keyData, err := os.ReadFile(filepath.Join(fixture, "identity.pub"))
		if err != nil {
			t.Fatal(err)
		}
		key, _, _, _, err := cryptossh.ParseAuthorizedKey(keyData)
		if err != nil {
			t.Fatal(err)
		}
		identity := key.Type() + " " + cryptossh.FingerprintSHA256(key)
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, binary, "go", host, "--ssh", "-v", "-F", config, "--", "printf", "payload")
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || string(out) != "payload" {
			t.Fatalf("SSH stdout = %q, error = %v\n%s", out, err, &stderr)
		}
		for _, detail := range []string{
			"Connecting to 127.0.0.1:2222", "Server host key verified",
			"Negotiated kex=", "Authenticated using publickey " + identity,
		} {
			if !strings.Contains(stderr.String(), detail) {
				t.Fatalf("missing %q in SSH diagnostics:\n%s", detail, &stderr)
			}
		}
		stderr.Reset()
		cmd = exec.CommandContext(ctx, binary, "go", host, "-v", "-F", config,
			"--ssh", "-o", "PubkeyAuthentication=no", "--", "printf", "unexpected")
		cmd.Stderr = &stderr
		if out, err := cmd.Output(); err == nil || len(out) != 0 ||
			!strings.Contains(stderr.String(), "Negotiated kex=") || strings.Contains(stderr.String(), "Authenticated using") {
			t.Fatalf("failed authentication: stdout %q, error %v\n%s", out, err, &stderr)
		}
	})
	scenario("slow shell typing previews visible input and keeps the next password hidden", func(t *testing.T, ctx context.Context) {
		// This unmarked line editor withholds the 't' and its erase until it
		// receives 'x'. Both edits must therefore be visible before its reply.
		const editor = `stty -echo -icanon min 1
key() { dd bs=1 count=1 2>/dev/null; }
printf '\r\nplain-shell> '
a=$(key); sleep 0.1; printf %s "$a"
b=$(key); sleep 0.1; printf %s "$b"
c=$(key); erase=$(key); d=$(key)
test "$erase" = "$(printf '\177')" || exit 1
printf '%s\b \b%s' "$c" "$d"
IFS= read -r submit
printf '\r\nPassword: '
password=$(dd bs=1 count="$1" 2>/dev/null)
test -n "$password" && printf '\r\nReceived <%s%s%s>\r\n' "$a" "$b" "$d"
`
		writeEditor := command(ctx, "go", host, "--", "sh", "-c", "cat > echo-editor.sh")
		writeEditor.Stdin = strings.NewReader(editor)
		if out, err := writeEditor.CombinedOutput(); err != nil {
			t.Fatalf("write line editor: %v\n%s", err, out)
		}
		const secret = "example-secret"
		cmd := command(ctx, "sh", host, "--no-profile")
		out, err := runTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected "+host, true)
			send("exec sh echo-editor.sh " + strconv.Itoa(len(secret)) + "\r")
			wait("plain-shell> ", true)
			send("g")
			wait("g", true)
			send("i")
			wait("i", true)
			send("t")
			wait("\x1b[4mt", true)
			send("\x7f")
			wait("\x1b[1X", true)
			send("x")
			wait("\x1b[4mx", true)
			send("\r")
			wait("Password: ", true)
			send(secret)
			wait("Received <gix>")
		})
		if err != nil || strings.Contains(out, secret) {
			t.Fatalf("shell exit %v, hidden input appeared: %v", err, strings.Contains(out, secret))
		}
	})

	scenario("program streams and exit status are independent of PTY selection", func(t *testing.T, ctx context.Context) {
		const script = `read -r line || exit 40
if test -t 0; then printf 'pty=<%s>' "$line"; exit 0; fi
if read -r extra; then exit 41; fi
printf '<%s><%s><%s>' "$line" "$1" "$2"
printf 'diagnostic' >&2
exit 23`
		for _, mode := range []string{"", "-T", "-t", "-tt"} {
			args := []string{"go", host}
			if mode != "" {
				args = append(args, mode)
			}
			cmd := command(ctx, append(args, "--", "sh", "-c", script, "fixture", "a b.txt", "")...)
			cmd.Stdin = strings.NewReader("stream input\n")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if mode == "-tt" {
				if err != nil || !strings.Contains(string(out), "pty=<stream input>") {
					t.Fatalf("%s: stdout %q, stderr %q, exit %v", mode, out, &stderr, err)
				}
				continue
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 23 || string(out) != "<stream input><a b.txt><>" ||
				!strings.HasSuffix(stderr.String(), "diagnostic") {
				t.Fatalf("%q: stdout %q, stderr %q, exit %v", mode, out, &stderr, err)
			}
		}
		// The same stdout carries literal markers, compressed records, and an
		// incompressible binary tail. Diagnostic output has its own SSH channel.
		data := bytes.Repeat([]byte{0xff, 0, 'z', '\n'}, 8<<10)
		tail := make([]byte, 8<<10)
		if _, err := rand.Read(tail); err != nil {
			t.Fatal(err)
		}
		data = append(data, tail...)
		cmd := command(ctx, "go", host, "--", "cat")
		cmd.Stdin = bytes.NewReader(data)
		if got, err := cmd.Output(); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("program stdout returned %d of %d bytes, %v", len(got), len(data), err)
		}
		// Disable PTY output translation to check the exact binary payload.
		cmd = command(ctx, "go", host, "-tt", "--", "sh", "-c",
			`stty -opost && printf '\377BEGIN' && head -c 24576 /dev/zero && printf 'END\377'`)
		want := append([]byte("\xffBEGIN"), make([]byte, 24576)...)
		want = append(want, "END\xff"...)
		if got, err := cmd.Output(); err != nil || !bytes.Contains(got, want) {
			t.Fatalf("redirected terminal returned %d bytes, %v", len(got), err)
		}
	})

	scenario("remote upgrades wait for old tasks to finish", func(t *testing.T, ctx context.Context) {
		const remoteName = "release-isolation"
		const localName = "local-upgrade-review"
		newer := filepath.Join(fixture, "sshore-other")
		installed := filepath.Join(t.TempDir(), "sshore")
		oldBinary, err := os.ReadFile(binary)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(installed, oldBinary, 0700); err != nil {
			t.Fatal(err)
		}

		remote := append([]string{"sh", host, "--name", remoteName, "--no-profile"}, ssh...)
		runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, installed, remote...), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + remoteName)
			send("\x02d")
			wait("Detached from " + host + ":" + remoteName)
			send("exit\n")
		})
		localShell := exec.CommandContext(ctx, installed, "sh", "--name", localName, "--no-profile")
		runOpenSSHTerminal(t, ctx, localShell, func(send func(string), wait terminalWait) {
			wait("Connected :" + localName)
			send("\x02d")
			wait("No shell attached.")
			send("exit\r")
		})

		connections := filepath.Join(os.Getenv("SSHORE_STATE_DIR"), "connections")
		if err := os.MkdirAll(connections, 0700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(connections, "install-preserves-state")
		if err := os.WriteFile(marker, []byte("existing local history"), 0600); err != nil {
			t.Fatal(err)
		}
		upgrade := func(answer string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, newer, "install", "--apply", ":"+installed)
			cmd.Stdin = strings.NewReader(answer + "\n")
			return cmd.CombinedOutput()
		}
		originalConfig, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		// The cached SSH route cannot reach its host during installation.
		offline := bytes.Replace(originalConfig, []byte("Port 2222"), []byte("Port 1"), 1)
		if err := os.WriteFile(config, offline, 0600); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.WriteFile(config, originalConfig, 0600); err != nil {
				t.Error(err)
			}
		}()
		if out, err := upgrade("n"); err == nil || !strings.Contains(string(out), localName) ||
			!strings.Contains(string(out), "cancelled; no tasks ended") {
			t.Fatalf("declined local upgrade: %v\n%s", err, out)
		}
		if out, err := exec.CommandContext(ctx, installed, "--version").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "sshore 0.0.0" {
			t.Fatalf("declined upgrade replaced the installed client: %v\n%s", err, out)
		}
		if out, err := upgrade("y"); err != nil || !strings.Contains(string(out), localName) ||
			strings.Contains(string(out), remoteName) {
			t.Fatalf("confirmed local upgrade: %v\n%s", err, out)
		}
		requireFile(t, marker, "existing local history")
		if out, err := exec.CommandContext(ctx, installed, "--version").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "sshore 0.0.1" {
			t.Fatalf("local upgrade did not publish the new client: %v\n%s", err, out)
		}

		if err := os.WriteFile(config, originalConfig, 0600); err != nil {
			t.Fatal(err)
		}
		root := deploymentRoot(t)
		check := remoteCheck(t, ctx)
		oldServer, newServer := root+"/0.0.0/sshore", root+"/0.0.1/sshore"
		connect := func() *exec.Cmd {
			args := append([]string{"go", host}, ssh...)
			return exec.CommandContext(ctx, installed, append(args, "--", newServer, "--version")...)
		}
		if out, err := connect().CombinedOutput(); err == nil ||
			!strings.Contains(string(out), "sshore kill "+host+" --all --reset") {
			t.Fatalf("remote upgrade with an active old task: %v\n%s", err, out)
		}
		check("test -x " + oldServer + " && test ! -e " + newServer)
		if out := remoteCLI(t, ctx, "list"); !strings.Contains(out, remoteName) {
			t.Fatalf("blocked upgrade stopped an old remote task:\n%s", out)
		}
		remoteCLI(t, ctx, "kill", remoteName)
		if out, err := connect().Output(); err != nil || strings.TrimSpace(string(out)) != "sshore 0.0.1" {
			t.Fatalf("remote upgrade after the old task stopped: %v\n%s", err, out)
		}
		check("test ! -e " + oldServer + " && test -x " + newServer)
	})

	scenario("copy uses default paths without a terminal", func(t *testing.T, ctx context.Context) {
		source := t.TempDir()
		tree := filepath.Join(source, "lf-copy-tree")
		if err := os.Mkdir(tree, 0700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(tree, "payload")
		if err := os.WriteFile(file, []byte("tree"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := command(ctx, "cp", file, host+":")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("copy to remote home: %v\n%s", err, out)
		}
		destination := t.TempDir()
		cmd = command(ctx, "cp", host+":payload", ":")
		cmd.Dir = destination
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("copy to current directory: %v\n%s", err, out)
		}
		requireFile(t, filepath.Join(destination, "payload"), "tree")
		run(t, ctx, "go", host, "--", "sh", "-c", "printf second > default-copy-second")
		batch := t.TempDir()
		cmd = command(ctx, "cp", host+":payload", host+":default-copy-second", ":")
		cmd.Dir = batch
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("copy batch to current directory: %v\n%s", err, out)
		}
		requireFile(t, filepath.Join(batch, "payload"), "tree")
		requireFile(t, filepath.Join(batch, "default-copy-second"), "second")
		cmd = command(ctx, "cp", "-r", ":", host+":default-source-copy")
		cmd.Dir = source
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("copy from current directory: %v\n%s", err, out)
		}
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "cat default-source-copy/lf-copy-tree/payload"); got != "tree" {
			t.Fatalf("copied content = %q", got)
		}
	})
	scenario("copy runs on one SSH host and preserves existing files", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c",
			"mkdir -p native-copy/in/empty native-copy/out && printf first > 'native-copy/in/a [1]' && printf second > native-copy/in/b && printf keep > 'native-copy/out/a [1]'")
		source := host + ":~/native-copy/in/"
		target := host + ":~/native-copy/out/"
		run(t, ctx, "cp", source+"b", target+"renamed")
		run(t, ctx, "cp", source+"b", target+"renamed", host+":~/native-copy/")
		run(t, ctx, "cp", "-r", source, target)
		run(t, ctx, "go", host, "--", "sh", "-c", `cd native-copy &&
			test "$(cat 'out/a [1]')" = keep && test "$(cat out/b)" = second &&
			test "$(cat b)" = second && test "$(cat renamed)" = second && test -d out/empty`)
	})
	scenario("recursive retries compare existing files and finish missing files", func(t *testing.T, ctx context.Context) {
		source := filepath.Join(t.TempDir(), "tree")
		if err := os.Mkdir(source, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a", "b", "c", "d"} {
			if err := os.WriteFile(filepath.Join(source, name), []byte(name), 0600); err != nil {
				t.Fatal(err)
			}
		}
		// An old fixed time distinguishes preserved mtimes from transfer time.
		for _, name := range []string{"a", "b", "c", "d"} {
			stamp := time.Unix(1000000000, 123456789)
			if err := os.Chtimes(filepath.Join(source, name), stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
		upload := []string{"cp", "-r", source, host + ":retry-dir"}
		run(t, ctx, upload...)
		run(t, ctx, "go", host, "--", "sh", "-c", "cd retry-dir/tree && printf X > b && touch -r a b")
		if out := run(t, ctx, upload...); !strings.Contains(out, "skipped 4 matching") {
			t.Fatal(out)
		}
		// Equal content with a different mtime is a quick-check conflict.
		run(t, ctx, "go", host, "--", "touch", "retry-dir/tree/a")
		if out, err := command(ctx, upload...).CombinedOutput(); err == nil || !strings.Contains(string(out), "conflicts: retry-dir/tree/a") {
			t.Fatalf("mtime conflict: %v %s", err, out)
		}
		run(t, ctx, "go", host, "--", "sh", "-c", "cd retry-dir/tree && printf longer > c && rm d")
		checkConflicts := func(args []string) {
			out, err := command(ctx, args...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "skipped 1 matching") || !strings.Contains(string(out), "tree/b") || !strings.Contains(string(out), "tree/c") {
				t.Fatalf("copy conflicts: %v\n%s", err, out)
			}
		}
		checkConflicts([]string{"cp", "-r", "--checksum", source, host + ":retry-dir"})
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "cd retry-dir/tree && cat a b c d"); got != "aXlongerd" {
			t.Fatal(got)
		}
		if err := os.Remove(filepath.Join(source, "d")); err != nil {
			t.Fatal(err)
		}
		checkConflicts([]string{"cp", "-r", "--checksum", host + ":retry-dir/tree", filepath.Dir(source)})
		requireFile(t, filepath.Join(source, "b"), "b")
		requireFile(t, filepath.Join(source, "c"), "c")
		requireFile(t, filepath.Join(source, "d"), "d")
		// A trailing separator selects the contents on either side, on first copy and retry.
		run(t, ctx, "cp", "-r", source+"/", host+":contents")
		contents := filepath.Join(t.TempDir(), "contents")
		run(t, ctx, "cp", "-r", host+":contents/", contents)
		requireFile(t, filepath.Join(contents, "a"), "a")
		for _, args := range [][]string{{"cp", "-r", source + "/", host + ":contents"}, {"cp", "-r", host + ":contents/", contents}} {
			if out := run(t, ctx, args...); !strings.Contains(out, "skipped 4 matching") {
				t.Fatal(out)
			}
		}
	})
	scenario("interrupting an upload releases the destination for a retry", func(t *testing.T, ctx context.Context) {
		dir := strings.TrimSpace(run(t, ctx, "go", host, "--", "mktemp", "-d"))
		remote := host + ":" + filepath.Join(dir, "payload")
		cmd := command(ctx, "cp", "-", remote)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		const stagedBytes = 8 << 20
		// Leave stdin open, then wait until all supplied bytes reached the staged
		// file. At that point the client is waiting for another stdin read.
		if _, err := stdin.Write(make([]byte, stagedBytes)); err != nil {
			t.Fatal(err)
		}
		for {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) == 1 && strings.HasPrefix(entries[0].Name(), ".sshore-") {
				info, err := entries[0].Info()
				if err != nil {
					t.Fatal(err)
				}
				if info.Size() == stagedBytes {
					break
				}
			}
			select {
			case <-ctx.Done():
				t.Fatal("upload did not stage all stdin bytes before the interrupt")
			case <-time.After(20 * time.Millisecond):
			}
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err == nil {
			t.Fatal("interrupted upload reported success")
		}
		// The two fixture accounts share a filesystem. Observe receiver cleanup directly.
		for {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) == 0 {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("interrupted upload left %v", entries)
			case <-time.After(20 * time.Millisecond):
			}
		}
		retry := command(ctx, "cp", "-", remote)
		retry.Stdin = strings.NewReader("complete")
		if out, err := retry.CombinedOutput(); err != nil {
			t.Fatalf("retry: %v\n%s", err, out)
		}
		requireFile(t, filepath.Join(dir, "payload"), "complete")
	})
	scenario("lf browses a remote archive without launching local programs", func(t *testing.T, ctx context.Context) {
		var data bytes.Buffer
		z := zip.NewWriter(&data)
		member, err := z.Create("docs/guide.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(member, "remote archive text\n"); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		home := run(t, ctx, "go", host, "--", "printenv", "HOME")
		archive := host + ":" + strings.TrimSpace(home) + "/lf-example.zip"
		upload := command(ctx, "cp", "-", archive)
		upload.Stdin = &data
		if out, err := upload.CombinedOutput(); err != nil {
			t.Fatalf("upload archive: %v\n%s", err, out)
		}
		browse := command(ctx, "lf", host)
		browse.Env = append(os.Environ(), "PAGER=cat")
		picked := filepath.Join(t.TempDir(), "picked")
		stdout, err := os.Create(picked)
		if err != nil {
			t.Fatal(err)
		}
		defer stdout.Close()
		browse.Stdout = stdout
		output, err := runTerminal(t, ctx, browse, func(send func(string), wait terminalWait) {
			wait("lf-example.zip", true)
			send("/lf-example.zip\r")
			wait("\x1b[7mlf-example.zip", true)
			send("l")
			wait("lf-example.zip!/", true)
			send("/docs\r")
			wait("\x1b[7mdocs", true)
			send("l")
			wait("lf-example.zip!/docs", true)
			send("/guide.txt\r")
			wait("\x1b[7mguide.txt", true)
			send("eioq")
		})
		if err != nil || strings.Contains(output, "remote archive text") || strings.Contains(output, "o Open") ||
			strings.Contains(output, "i Pager") || strings.Contains(output, "e Edit") {
			t.Fatalf("remote archive actions: %v\n%s", err, output)
		}
		requireFile(t, picked, strings.TrimSpace(home)+"\n")
	})
	scenario("lp lists TCP by default and includes UDP on request locally and over SSH", func(t *testing.T, ctx context.Context) {
		udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer udp.Close()
		port := strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)
		localRow := []string{"UDP", port, "127.0.0.1", strconv.Itoa(os.Getpid())}
		for _, machine := range []string{"", host} {
			for _, includeUDP := range []bool{false, true} {
				args := []string{"lp"}
				if includeUDP {
					args = append(args, "--udp")
				}
				cmd := exec.CommandContext(ctx, binary, args...)
				if machine != "" {
					cmd = command(ctx, append(args, machine)...)
				}
				table, err := cmd.Output()
				if err != nil {
					t.Fatal(err)
				}
				header, rows, _ := strings.Cut(string(table), "\n")
				if strings.ContainsRune(string(table), '\x1b') || strings.Join(strings.Fields(header), " ") != "PROTO PORT ADDRESS PID PROCESS" {
					t.Fatalf("unexpected table: %s", table)
				}
				var tcp, listedUDP, ownedUDP bool
				for line := range strings.SplitSeq(rows, "\n") {
					fields := strings.Fields(line)
					if len(fields) < 5 {
						continue
					}
					tcp = tcp || slices.Equal(fields[:3], []string{"TCP", "2222", "127.0.0.1"})
					listedUDP = listedUDP || slices.Equal(fields[:3], localRow[:3])
					ownedUDP = ownedUDP || slices.Equal(fields[:4], localRow)
				}
				// The fixture shares loopback. Only the local account can identify our process.
				if !tcp || listedUDP != includeUDP || ownedUDP != (includeUDP && machine == "") {
					t.Fatalf("wrong listeners for %v:\n%s", cmd.Args, table)
				}
			}
		}
	})
	scenario("lp inside an attached shell can be piped on the remote host", func(t *testing.T, ctx context.Context) {
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "port-list", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":port-list")
			send("sshore lp | awk '$1 == \"TCP\" && $2 == 2222 {print \"REMOTE_PORT=\" $2}'\n")
			wait("REMOTE_PORT=2222")
			send("exit\n")
		})
	})
	scenario("sudo sshore lp sees listener owners in a managed shell", func(t *testing.T, ctx context.Context) {
		udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer udp.Close()
		port := udp.LocalAddr().(*net.UDPAddr).Port
		owner := fmt.Sprintf(" | awk '$1 == \"UDP\" && $2 == %d {print \"PORT_\" \"OWNER=\" $4}'\n", port)
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "sudo-port-list", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":sudo-port-list")
			send("sudo sshore lp | awk '$1 == \"TCP\" && $2 == 2222 {print \"TCP_\" \"PORT=\" $2}'\n")
			wait("TCP_PORT=2222")
			// The SSH account shares this loopback but cannot inspect the test process.
			send("sshore lp --udp" + owner)
			wait("PORT_OWNER=-")
			send("sudo sshore lp --udp" + owner)
			wait("PORT_OWNER=" + strconv.Itoa(os.Getpid()))
			send("sudo --version\n")
			wait("Sudo version")
			send("sudo -n id -u >/dev/null 2>&1 || printf 'SUDO_OTHER_%s\\n' DENIED\n")
			wait("SUDO_OTHER_DENIED")
			send("exit\n")
		})
	})
	scenario("local console opens a shell in a quoted directory", func(t *testing.T, ctx context.Context) {
		folder := filepath.Join(t.TempDir(), "quoted directory")
		if err := os.Mkdir(folder, 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, binary, "sh", "--name", "picker-local", "--no-profile", "--no-login")
		runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected :picker-local")
			send("exit\n")
			wait("No shell attached.")
			wait("sshore on ", true)
			send("where\r")
			wait("unknown command \"where\"")
			send("sh \":" + folder + "\"\r")
			wait("Connected :")
			send("pwd\n")
			wait(folder)
			send("exit\n")
			wait("No shell attached.")
			wait("sshore on ", true)
			send("exit\r")
		})
	})
	scenario("attached command console rejects lf and returns to the shell", func(t *testing.T, ctx context.Context) {
		endpoint := host + ":console-browser"
		cmd := command(ctx, "sh", host, "--name", "console-browser", "--no-profile")
		runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			send("\x02:")
			wait("sshore on ", true)
			send("lf\r")
			wait("unknown command \"lf\"", true)
			send("exit\r")
			wait("\x1b[?1049l", true)
			send("printf 'BROWSER_%s\\n' returned\n")
			wait("BROWSER_returned")
			send("exit\n")
			wait("Exited " + endpoint)
		})
	})
	scenario("file routed through a shell requires consent", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "printf 'approved content' > approval-source")
		declined, approved := filepath.Join(dir, "declined"), filepath.Join(dir, "approved")
		endpoint := host + ":approval"
		child := host + ":approval-child"
		cmd := command(ctx, "sh", host, "--name", strings.TrimPrefix(endpoint, host+":"), "--no-profile")
		runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			send("sshore sh --name approval-child --no-profile\n")
			wait("Connected " + child)
			send("sshore cp :approval-source ::" + declined + " && touch ran-after-refusal; printf 'DENIED_%s\\n' \"$?\"\n")
			wait("Approve this request? [y/N]", true)
			// Keys typed with the local response must never run in the remote shell.
			send("\rtouch approval-input-leaked\r")
			wait("approval cancelled")
			wait("DENIED_1")
			if _, err := os.Stat(declined); !os.IsNotExist(err) {
				t.Fatalf("declined copy created the destination: %v", err)
			}
			send("sshore cp :approval-source ::" + approved + " && test ! -e ran-after-refusal && test ! -e approval-input-leaked && printf 'COPY_%s\\n' done\n")
			wait("Approve this request? [y/N]", true)
			send("y\r")
			wait("Save as:", true)
			wait(approved, true)
			send("\r")
			wait("Saved " + approved)
			wait("COPY_done")
			requireFile(t, approved, "approved content")
			send("exit\n")
			wait("Connected " + endpoint)
			send("exit\n")
			wait("Exited " + endpoint)
		})
	})

	scenario("withdrawing the copy command closes approval and restores its shell", func(t *testing.T, ctx context.Context) {
		dest := filepath.Join(t.TempDir(), "withdrawn")
		endpoint := host + ":withdraw-copy"
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "withdraw-copy", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			// Only the copy child exits. Its parent shell stays alive throughout the review.
			send("mkdir -p withdraw-copy && cd withdraw-copy && mkfifo signal && echo data > source\n")
			send("sshore cp :source ::" + dest + " & helper=$!; read -r _ < signal; " +
				"test \"$(readlink /proc/$helper/exe)\" = \"$(readlink -f \"$(command -v sshore)\")\" && kill \"$helper\"; wait \"$helper\"\n")
			wait("Approve this request?", true)
			run(t, ctx, "go", host, "--", "sh", "-c", "echo withdraw > withdraw-copy/signal")
			wait("Connected " + endpoint)
			send("printf 'RESTORED_%s\\n' \"${PWD##*/}\"; exit\n")
			wait("RESTORED_withdraw-copy")
			wait("Exited " + endpoint)
		})
		if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("withdrawn copy destination: %v", err)
		}
	})

	scenario("approved directory copies round trip through the selected roots", func(t *testing.T, ctx context.Context) {
		dest := filepath.Join(t.TempDir(), "chosen")
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir -p tree-source/empty tree-target && printf payload > tree-source/file && cp tree-source/file tree-target/file && touch -t 200101010000 tree-target/file")
		cmd := command(ctx, "sh", host, "--name", "tree-copy", "--no-profile")
		runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":tree-copy")
			send("sshore cp -r :tree-source ::" + dest + "\n")
			wait("Approve this request?", true)
			send("y\r")
			wait("Save directory as:", true)
			wait(dest, true)
			send("\r")
			wait("Connected " + host + ":tree-copy")
			requireFile(t, filepath.Join(dest, "file"), "payload")
			// The resumed attachment can receive another approval as soon as it accepts input.
			send("sshore cp -r --checksum ::" + dest + "/ :tree-target\n")
			wait("Approve this request?", true)
			send("y\r")
			wait("Local directory to upload:", true)
			wait(dest, true)
			send("\r")
			wait("skipped 1 matching")
			wait("Connected " + host + ":tree-copy")
			send("exit\n")
		})
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "test -d tree-target/empty && cat tree-target/file"); got != "payload" {
			t.Fatalf("uploaded tree content = %q", got)
		}
	})

	scenario("approval resumes requesting shell and resources outlive it", func(t *testing.T, ctx context.Context) {
		// The requesting shell owns the dialogue, but the approving account
		// owns the resources it creates. Ending the shell must leave them usable.
		endpoint := host + ":approval-return"
		cleanup := func() {
			_, _ = command(ctx, "kill", strings.TrimPrefix(endpoint, host+":")).CombinedOutput()
		}
		cleanup()
		defer cleanup()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
		probe, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		localPort := strconv.Itoa(probe.Addr().(*net.TCPAddr).Port)
		probe.Close()
		point := t.TempDir()
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir -p approval-lifecycle")
		quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
		parent := exec.CommandContext(ctx, binary, "sh", "--name", "approval-parent", "--no-profile", "--no-login")
		runOpenSSHTerminal(t, ctx, parent, func(send func(string), wait terminalWait) {
			wait("Connected :approval-parent")
			send("sshore sh " + host + " --name approval-return --no-profile --ssh -F " + quote(config) + "\n")
			wait("Connected " + endpoint)
			send("sshore sh --name approval-mount-child --no-profile\n")
			wait("Connected " + host + ":approval-mount-child")
			send("printf '%s\\n' \"$$\" > approval-lifecycle/shell.pid && sshore mount :approval-lifecycle :: --read-only\n")
			wait("Mountpoint (Enter to approve", true)
			send("\x03")
			wait("approval cancelled")
			wait("Connected " + host + ":approval-mount-child")
			send("sshore mount :approval-lifecycle :: --read-only\n")
			wait("Mountpoint (Enter to approve", true)
			send(point + "\r")
			wait("Started mount/")
			wait("Connected " + host + ":approval-mount-child")
			send("exit\n")
			wait("Connected " + endpoint)
			prompt := "Local target port (Enter to approve, Ctrl-C to cancel):"
			send("sshore fwd :" + port + " ::\n")
			wait(prompt+" "+port, true)
			send("\x03")
			wait("approval cancelled")
			wait("Connected " + endpoint)
			probe, err := net.Listen("tcp4", "127.0.0.1:"+localPort)
			if err != nil {
				t.Fatalf("declined forward left its listener active: %v", err)
			}
			probe.Close()
			send("sshore fwd ::" + localPort + " :" + port + "\n")
			wait("Local source port (Enter to approve, Ctrl-C to cancel):", true)
			send("\r")
			failed := wait("forward startup failed (::" + localPort + " -> " + host + ":" + port + ")")
			if !strings.Contains(failed, "remote listener: listen tcp4 127.0.0.1:"+port) {
				t.Fatalf("unexpected bind error: %s", failed)
			}
			wait("Connected " + endpoint)
			// The requesting shell can suggest a port. The origin user owns the
			// listener and may replace that suggestion without changing the remote service.
			send("sshore fwd :" + port + " ::" + port + "\n")
			wait(prompt, true)
			send("\x15" + localPort + "\r")
			if line := wait("Started forward/"); !strings.Contains(line, host+":"+port+" -> ::"+localPort) {
				t.Fatalf("unexpected forward mapping: %s", line)
			}
			wait("Connected " + endpoint)
			send("exit\n")
			wait("Now in: calling terminal")
			send("exit\n")
			wait("No shell attached.")
			send("exit\r")
		})
		account, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(account.HomeDir, ".sshore", "history.db")); err != nil {
			t.Fatalf("deployment history database: %v", err)
		}
		logDir := filepath.Join(account.HomeDir, ".sshore", "logs")
		assertEvent := func(log string, fields map[string]string) {
			t.Helper()
			for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
				parts := strings.SplitN(line, "] ", 3)
				if len(parts) != 3 || !strings.HasPrefix(parts[0], "[") || !strings.HasPrefix(parts[1], "[") {
					t.Fatalf("invalid log entry: %s", line)
				}
				stamp := strings.TrimPrefix(parts[0], "[")
				if _, err := time.Parse(time.RFC3339, stamp); err != nil || !strings.HasSuffix(stamp, "Z") {
					t.Fatalf("expected a readable UTC timestamp: %s", line)
				}
				message := fields["m"]
				if !strings.HasPrefix(parts[2], message) || (len(parts[2]) > len(message) && parts[2][len(message)] != ' ') {
					continue
				}
				matches := true
				for key, value := range fields {
					if key == "m" {
						continue
					}
					if key == "l" {
						matches = matches && strings.EqualFold(strings.TrimPrefix(parts[1], "["), value)
						continue
					}
					if strings.Contains(value, " ") {
						value = strconv.Quote(value)
					}
					if !strings.Contains(" "+parts[2]+" ", " "+key+"="+value+" ") {
						matches = false
						break
					}
				}
				if matches {
					return
				}
			}
			t.Fatalf("missing log event %v", fields)
		}
		readLog := func(name string) string {
			t.Helper()
			data, err := os.ReadFile(filepath.Join(logDir, name))
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		audit := readLog("client.log")
		assertEvent(audit, map[string]string{"m": "task_created", "cmd": "shell"})
		for _, decision := range []string{"not granted", "granted"} {
			assertEvent(audit, map[string]string{"m": "approval", "op": "mount", "decision": decision})
		}
		if strings.Contains(audit, point) {
			t.Fatal("audit log recorded the approved mount path")
		}
		for _, kind := range []string{"mount", "forward"} {
			assertEvent(readLog("daemon.log"), map[string]string{"m": kind + " started"})
		}
		remoteLog := run(t, ctx, "go", host, "--", "sh", "-c", `cat "$HOME"/.sshore/logs/daemon-*-0.0.0.log`)
		assertEvent(remoteLog, map[string]string{"m": "shell attached"})

		// End the requesting shell as well as its frontend before exercising fresh I/O.
		// It may already have ended with the parent.
		cleanup()
		run(t, ctx, "go", host, "--", "sh", "-c", `! kill -0 "$(cat approval-lifecycle/shell.pid)" 2>/dev/null`)
		inventory := string(local(t, ctx, "list"))
		resourceID := func(detail string) string {
			t.Helper()
			for _, line := range strings.Split(inventory, "\n") {
				if strings.Contains(line, detail) {
					return strings.Fields(line)[0]
				}
			}
			t.Fatalf("resource %q missing after shell exit:\n%s", detail, inventory)
			return ""
		}
		mountID := resourceID(point)
		defer local(t, ctx, "kill", mountID)
		forwardID := resourceID("::" + localPort)
		go func() {
			c, err := listener.Accept()
			if err == nil {
				defer c.Close()
				_, _ = io.WriteString(c, "still forwarding\n")
			}
		}()
		c, err := net.DialTimeout("tcp4", "127.0.0.1:"+localPort, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if got, err := io.ReadAll(c); err != nil || string(got) != "still forwarding\n" {
			t.Fatalf("new forwarded connection after shell exit: %q (%v)", got, err)
		}
		local(t, ctx, "kill", forwardID)
		run(t, ctx, "go", host, "--", "sh", "-c", "printf independent > approval-lifecycle/after-exit")
		requireFile(t, filepath.Join(point, "after-exit"), "independent")
		// A new SSH login can use the mounted directory after the approving session has gone.
		local(t, ctx, "go", point+":", "--", "sh", "-c", `test "$PWD" = "$HOME/approval-lifecycle" && test -f after-exit`)
		clientLog := filepath.Join(logDir, "client.log")
		padding := "[1970-01-01T00:00:00Z] [INFO] rotation fixture\n"
		file, err := os.OpenFile(clientLog, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.WriteString(strings.Repeat(padding, 1024*1024/len(padding)+1))
		if err := errors.Join(err, file.Close()); err != nil {
			t.Fatal(err)
		}
		local(t, ctx, "cp", ":"+filepath.Join(point, "after-exit"), ":"+filepath.Join(t.TempDir(), "copy"))
		log := readLog("client.log")
		assertEvent(log, map[string]string{"m": "files_copied", "cmd": "copy"})
		if lines := strings.Count(strings.TrimSpace(log), "\n") + 1; lines != 1 {
			t.Fatalf("successful copy wrote %d audit records after rotation: %s", lines, log)
		}

		missing := ":" + filepath.Join(t.TempDir(), "missing")
		failedCopy := exec.CommandContext(ctx, binary, "cp", missing, ":"+t.TempDir())
		if out, err := failedCopy.CombinedOutput(); err == nil {
			t.Fatalf("copy of a missing file succeeded: %s", out)
		}
		failedLog := strings.TrimPrefix(readLog("client.log"), log)
		assertEvent(failedLog, map[string]string{"m": "command_failed", "cmd": "copy", "l": "error"})
		if !strings.Contains(failedLog, " exit=") || strings.Contains(failedLog, " exit=0\n") {
			t.Fatalf("expected a failed copy event with a nonzero exit status: %s", failedLog)
		}
		backups, err := filepath.Glob(filepath.Join(logDir, "client-*.log"))
		if err != nil || len(backups) != 1 {
			t.Fatalf("expected one rotated client log, got %v (%v)", backups, err)
		}
		assertEvent(readLog(filepath.Base(backups[0])), map[string]string{"m": "approval", "op": "mount", "decision": "granted"})

	})

	scenario("forward credential prompt stays in local approval screen", func(t *testing.T, ctx context.Context) {
		identity := filepath.Join(fixture, "identity")
		rawKey, err := os.ReadFile(identity)
		if err != nil {
			t.Fatal(err)
		}
		temp := t.TempDir()
		encryptedKey := filepath.Join(temp, "encrypted-key")
		if err := os.WriteFile(encryptedKey, rawKey, 0600); err != nil {
			t.Fatal(err)
		}
		keygen := exec.CommandContext(ctx, "ssh-keygen", "-p", "-P", "", "-N", "fixture-passphrase", "-f", encryptedKey)
		if out, err := keygen.CombinedOutput(); err != nil {
			t.Fatalf("encrypt fixture key: %v\n%s", err, out)
		}
		plain, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		encrypted := bytes.Replace(plain, []byte(strconv.Quote(identity)), []byte(strconv.Quote(encryptedKey)), 1)
		approvalConfig := filepath.Join(temp, "ssh_config")
		setConfig := func(data []byte) {
			t.Helper()
			if err := os.WriteFile(approvalConfig, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		setConfig(plain)
		endpoint := host + ":approval-credentials"
		cmd := exec.CommandContext(ctx, binary, "sh", host, "--name", "approval-credentials", "--no-profile", "--ssh", "-F", approvalConfig)
		credential := "Passphrase for " + encryptedKey + ": "
		transcript, err := runTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			setConfig(encrypted)
			send("sshore fwd :9090 ::9091\n")
			wait("Local target port (Enter to approve, Ctrl-C to cancel):", true)
			send("\r")
			wait(credential, true)
			setConfig(plain)
			send("\x03")
			wait("Connected " + endpoint)
			send("printf 'CREDENTIAL_EXIT_%s\\n' \"$?\"; exit\n")
			wait("CREDENTIAL_EXIT_1")
			wait("Exited " + endpoint)
		})
		before, _, found := strings.Cut(transcript, credential)
		if err != nil || !found || strings.LastIndex(before, "\x1b[?1049h") <= strings.LastIndex(before, "\x1b[?1049l") {
			t.Fatalf("credential prompt outside the approval screen: %v\n%s", err, transcript)
		}
	})

	scenario("forward uses the other port without a terminal in either direction", func(t *testing.T, ctx context.Context) {
		probe, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(probe.Addr().(*net.TCPAddr).Port)
		probe.Close()
		remote, localEndpoint := host+":"+port, ":"+port
		for _, endpoints := range [][3]string{
			{remote, ":", remote + " -> " + localEndpoint},
			{":", remote, localEndpoint + " -> " + remote},
		} {
			out := run(t, ctx, "fwd", "-v", endpoints[0], endpoints[1])
			_, description, _ := strings.Cut(out, "Started forward/")
			name, _, _ := strings.Cut(description, ":")
			if name == "" {
				t.Fatalf("forward did not start: %s", out)
			}
			inventory := string(local(t, ctx, "list"))
			local(t, ctx, "kill", name)
			if !strings.Contains(out, "Negotiated kex=") {
				t.Fatalf("missing forward SSH diagnostics: %s", out)
			}
			if !strings.Contains(inventory, endpoints[2]) {
				t.Fatalf("missing mapping %s in %s", endpoints[2], inventory)
			}
		}
	})
	scenario("a forward batch mirrors ports and keeps separate tasks after one origin approval", func(t *testing.T, ctx context.Context) {
		freePorts := func() [2]string {
			var ports [2]string
			for i := range ports {
				p, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				ports[i] = strconv.Itoa(p.Addr().(*net.TCPAddr).Port)
			}
			return ports
		}
		task := func(line string) string {
			t.Helper()
			_, description, _ := strings.Cut(line, "Started forward/")
			name, _, _ := strings.Cut(description, ":")
			if name == "" {
				t.Fatalf("missing forward task in %q", line)
			}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_, _ = command(cleanup, "kill", name).CombinedOutput()
			})
			return name
		}
		// Two occupied targets must both be reported after the free targets start.
		busy, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		blocked := strconv.Itoa(busy.Addr().(*net.TCPAddr).Port)
		ports := freePorts()

		output, err := command(ctx, "fwd", host+":2222", host+":"+ports[0], host+":"+blocked, host+":"+ports[1], ":").CombinedOutput()
		lines := strings.Split(strings.TrimSpace(string(output)), "\n")
		if err == nil || len(lines) != 4 || !strings.Contains(lines[2], host+":2222 -> :2222") || !strings.Contains(lines[3], host+":"+blocked+" -> :"+blocked) {
			t.Fatalf("unexpected batch result: %v\n%s", err, output)
		}
		started := lines[:2]
		for i, line := range started {
			task(line)
			if mapping := host + ":" + ports[i] + " -> :" + ports[i]; !strings.Contains(line, mapping) {
				t.Fatalf("missing mapping %s in %s", mapping, line)
			}
		}

		ports = freePorts()
		endpoint := host + ":approval-batch"
		var tasks [2]string
		// Both fixture accounts share loopback. Use unused ports so the
		// listener can bind and check mappings without dialling back into it.
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "approval-batch", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			request := "sshore fwd 2222 " + ports[0] + " " + ports[1] + " ::\n"
			send(request)
			wait("Approve this request? [y/N]", true)
			send("\r")
			wait("approval cancelled")
			wait("Connected " + endpoint)
			// Both ports must still be available after declining the whole batch.
			send(request)
			for _, port := range ports {
				wait(host + ":" + port + " -> ::" + port)
			}
			wait("Approve this request? [y/N]", true)
			send("yes\r")
			for i, port := range ports {
				line := wait("Started forward/")
				tasks[i] = task(line)
				if mapping := host + ":" + port + " -> ::" + port; !strings.Contains(line, mapping) {
					t.Fatalf("missing approved mapping %s in %s", mapping, line)
				}
			}
			wait(host+":2222 -> ::2222:", true)
			wait("Connected " + endpoint)
			send("printf 'PARTIAL_EXIT_%s\\n' \"$?\"; exit\n")
			wait("PARTIAL_EXIT_1")
			wait("Exited " + endpoint)
		})
		local(t, ctx, "kill", tasks[0])
		assertInventory(t, ctx, "forward/"+tasks[0], false)
		assertInventory(t, ctx, "forward/"+tasks[1], true)
	})
	scenario("attached lf uses the remote pager and returns the remote path", func(t *testing.T, ctx context.Context) {
		const childDir = "with spaces"
		remote := run(t, ctx, "go", host, "--", "sh", "-c", "mkdir -p 'lf-pager-root/with spaces' && cd lf-pager-root && "+
			"printf 'Remote pager contents\\n' > 'with spaces/remote-pager.txt' && pwd")
		selected := filepath.Join(strings.TrimSpace(remote), childDir)
		cmd := command(ctx, "sh", host, "--name", "lf-remote-pager", "--no-profile")
		// Only the pager configured on the browsing machine should run.
		cmd.Env = append(os.Environ(), "PAGER=false")
		runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":lf-remote-pager")
			send("cd lf-pager-root && dir=$(PAGER=cat sshore lf) && printf 'PICKED_%s=%s\\n' CWD \"$dir\"\n")
			wait(childDir, true)
			send("/" + childDir + "\r")
			wait("\x1b[7m"+childDir, true)
			send("l")
			wait(selected, true)
			send("/remote-pager.txt\ri")
			wait("Remote pager contents")
			wait("\x1b[7mremote-pager.txt", true)
			send("q")
			wait("PICKED_CWD=" + selected)
			send("exit\n")
		})
	})
	scenario("explicit origin lf switches machines and remembers each position", func(t *testing.T, ctx context.Context) {
		remote := run(t, ctx, "go", host, "--", "sh", "-c", "mkdir -p lf-remote/remote-view && "+
			"touch lf-remote/remote-view/remote-marker && cd lf-remote/remote-view && pwd")
		remoteDir := strings.TrimSpace(remote)
		origin := t.TempDir()
		localDir := filepath.Join(origin, "origin-browser-view")
		if err := os.Mkdir(localDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localDir, "origin-only.txt"), []byte("Local pager contents\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := command(ctx, "sh", host, "--name", "lf-browser-parent", "--no-profile")
		cmd.Dir = origin
		cmd.Env = append(os.Environ(), "PAGER=cat")
		child := host + ":lf-browser-child"
		transcript, err := runTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":lf-browser-parent")
			// Exercise the route through the parent back to the original client.
			send("sshore sh --name lf-browser-child --no-profile\n")
			wait("Connected " + child)
			send("cd lf-remote && dir=$(sshore lf) && printf 'REMOTE_%s\\n' \"$dir\"\n")
			wait("remote-view", true)
			send("\tq")
			wait("REMOTE_" + filepath.Dir(remoteDir))
			send("dir=$(sshore lf ::) && printf 'LOCAL_%s\\n' \"$dir\"\n")
			wait("origin-browser-view", true)
			send("/origin-browser-view\r")
			wait("\x1b[7morigin-browser-view", true)
			send("l")
			wait(localDir, true)
			send("/origin-only.txt\ri")
			wait("Local pager contents")
			wait("\x1b[7morigin-only.txt", true)
			send("\t")
			wait("remote-view", true)
			send("/remote-view\r")
			wait("\x1b[7mremote-view", true)
			send("l")
			wait(remoteDir, true)
			send("/remote-marker\r")
			wait("\x1b[7mremote-marker", true)
			// Each browser resumes its own highlighted file within its subdirectory.
			send("\t")
			wait("\x1b[7morigin-only.txt", true)
			send("\t")
			wait("\x1b[7mremote-marker", true)
			send("\t")
			wait("\x1b[7morigin-only.txt", true)
			send("q")
			wait("LOCAL_" + localDir)
			send("dir=$(sshore lf ::); printf 'CANCELLED_%s=<%s>\\n' \"$?\" \"$dir\"\n")
			wait("origin-browser-view", true)
			send("\x03")
			wait("CANCELLED_1=<>")
			send("exit\n")
			wait("Connected " + host + ":lf-browser-parent")
			send("exit\n")
		})
		if err != nil {
			t.Fatalf("file browser: %v\n%s", err, transcript)
		}
	})
	scenario("local file browser closes when its source shell ends", func(t *testing.T, ctx context.Context) {
		origin := t.TempDir()
		if err := os.WriteFile(filepath.Join(origin, "local-scope-marker"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := command(ctx, "sh", host, "--name", "lf-expiry", "--no-profile")
		cmd.Dir = origin
		output, err := runTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":lf-expiry")
			send("sshore lf ::\n")
			wait("local-scope-marker", true)
			remoteCLI(t, ctx, "kill", "lf-expiry")
			wait("browser disconnected", true)
		})
		if err == nil || ctx.Err() != nil {
			t.Fatalf("lf returned %v after its source ended: %s", err, output)
		}
	})
	scenario("UDP forwards preserve datagrams and return replies to each sender", func(t *testing.T, ctx context.Context) {
		// The two accounts share the fixture's loopback, so the test can drive
		// the service and both clients in either forwarding direction.
		bind := func() *net.UDPConn {
			sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			return sock
		}
		service := bind()
		defer service.Close()
		source := strconv.Itoa(service.LocalAddr().(*net.UDPAddr).Port)
		for _, mode := range []string{"forward", "reverse", "origin", "origin reverse"} {
			probe := bind()
			dest := probe.LocalAddr().(*net.UDPAddr)
			probe.Close()
			port := strconv.Itoa(dest.Port)
			var out string
			switch mode {
			case "forward":
				out = run(t, ctx, "forward", "--udp", host+":"+source, port)
			case "reverse":
				out = run(t, ctx, "forward", "--udp", source, host+":"+port)
			case "origin", "origin reverse":
				from, to := ":"+source, "::"+port
				if mode == "origin reverse" {
					from, to = "::"+source, ":"+port
				}
				var err error
				out, err = runTerminal(t, ctx, command(ctx, "sh", host, "--no-profile"), func(send func(string), wait terminalWait) {
					wait("Connected " + host + ":")
					send("sshore forward --udp " + from + " " + to + "\n")
					wait("Enter to approve", true)
					send("\r")
					wait("Started forward/")
					wait("Connected " + host + ":")
					send("exit\n")
				})
				if err != nil {
					t.Fatalf("%s: %v\n%s", mode, err, out)
				}
			}
			_, task, ok := strings.Cut(out, "Started forward/")
			name, _, _ := strings.Cut(task, ":")
			if !ok || name == "" {
				t.Fatalf("missing task: %s", out)
			}
			if !strings.Contains(string(local(t, ctx, "list")), "UDP ") {
				t.Fatal("missing UDP task")
			}
			checkUDPExchange(t, service, dest)
			local(t, ctx, "kill", name)
			// For a reverse forward the remote listener closes after it sees the SSH channel close.
			deadline := time.Now().Add(3 * time.Second)
			for {
				again, err := net.ListenUDP("udp4", dest)
				if err == nil {
					again.Close()
					break
				}
				if !errors.Is(err, unix.EADDRINUSE) || time.Now().After(deadline) {
					t.Fatalf("stopped %s retained its UDP port: %v", mode, err)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	})
	scenario("reverse forward relays data", func(t *testing.T, ctx context.Context) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		probe, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		remotePort := strconv.Itoa(probe.Addr().(*net.TCPAddr).Port)
		probe.Close()
		localPort := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
		start, err := command(ctx, "forward", ":"+localPort, host+":"+remotePort).CombinedOutput()
		if err != nil {
			t.Fatalf("start reverse forward: %s (%v)", start, err)
		}
		_, task, found := strings.Cut(string(start), "Started forward/")
		name, _, _ := strings.Cut(task, ":")
		if !found || name == "" {
			t.Fatalf("reverse forward did not start: %s", start)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, binary, "kill", name).Run()
		})
		inventory, err := exec.CommandContext(ctx, binary, "list").CombinedOutput()
		if err != nil || !strings.Contains(string(inventory), ":"+localPort+" -> "+host+":"+remotePort) ||
			strings.Contains(string(inventory), "REMOTE") {
			t.Fatalf("reverse forward inventory: %s (%v)", inventory, err)
		}
		// On the SSH host the same forward is visible from its origin connection.
		remoteList := remoteCLI(t, ctx, "list")
		if !strings.Contains(remoteList, "HOST  origin") || !strings.Contains(remoteList, "::"+localPort+" -> :"+remotePort) {
			t.Fatalf("forward on SSH host: %s", remoteList)
		}
		// The fixture shares a hostname across its two SSH accounts. Both
		// trees show the viewing account first and qualify the peer's name.
		localTree := string(local(t, ctx, "ps"))
		if !strings.Contains(localTree, hostname+" (this machine)\n") ||
			!strings.Contains(normalizeTree(localTree), "    "+hostname+" ("+host+")\n") ||
			!strings.Contains(normalizeTree(localTree), "        forward/"+name+"  R") {
			t.Fatalf("forward missing beneath the SSH peer:\n%s", localTree)
		}
		tree := remoteCLI(t, ctx, "ps")
		if !strings.Contains(tree, hostname+" (this machine)\n") ||
			!strings.Contains(normalizeTree(tree), "    "+hostname+" (origin)\n") ||
			!strings.Contains(normalizeTree(tree), "        forward/"+name+"  R") {
			t.Fatalf("forward missing beneath the client peer:\n%s", tree)
		}
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "forward-peer", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":forward-peer")
			tree := string(local(t, ctx, "ps"))
			// The shell records the endpoint. The forward has only the alias
			// and hostname, but both should use the same label for this peer.
			if strings.Contains(tree, hostname+" ("+host+")\n") ||
				!strings.Contains(tree, hostname+" ("+host+" · sshore-fixture@127.0.0.1:2222)") ||
				!strings.Contains(tree, hostname+" (this machine)\n") {
				t.Fatalf("shell and forward should use the same qualified peer label:\n%s", tree)
			}
			send("exit\n")
			wait("Exited ")
		})

		go func() {
			conn, err := listener.Accept()
			if err == nil {
				defer conn.Close()
				_, _ = io.WriteString(conn, "forwarded across OpenSSH\n")
			}
		}()
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", "127.0.0.1:"+remotePort)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if got, err := io.ReadAll(conn); err != nil || string(got) != "forwarded across OpenSSH\n" {
			t.Fatalf("reverse forward delivered %q (%v)", got, err)
		}
		ref := findResource(t, local(t, ctx, "list"), "forward/"+name)
		if ref.Identity == "" || ref.ShortID == "" {
			t.Fatalf("missing identity for forward/%s", name)
		}
		local(t, ctx, "kill", ref.ShortID)
		assertInventory(t, ctx, "forward/"+name, false)
	})
	proxyConfig := func(t *testing.T, proxy net.Listener) string {
		t.Helper()
		dir := t.TempDir()
		port := strconv.Itoa(proxy.Addr().(*net.TCPAddr).Port)
		knownHosts, configFile := filepath.Join(dir, "known_hosts"), filepath.Join(dir, "config")
		for _, file := range []struct{ from, to, old, replacement string }{
			{filepath.Join(fixture, "known_hosts"), knownHosts, "[127.0.0.1]:2222", "[127.0.0.1]:" + port},
			{config, configFile, "Port 2222", "Port " + port},
		} {
			data, err := os.ReadFile(file.from)
			if err != nil {
				t.Fatal(err)
			}
			data = bytes.ReplaceAll(data, []byte(file.old), []byte(file.replacement))
			data = bytes.ReplaceAll(data, []byte(filepath.Join(fixture, "known_hosts")), []byte(knownHosts))
			if err := os.WriteFile(file.to, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return configFile
	}
	scenario("live-on reconnects after launch and manual attach without replaying input", func(t *testing.T, ctx context.Context) {
		proxy, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		connections := make(chan net.Conn, 1)
		connecting := make(chan struct{})
		stalled := make(chan net.Conn, 1)
		go func() {
			for attempt := 1; ; attempt++ {
				front, err := proxy.Accept()
				if err != nil {
					return
				}
				switch attempt {
				case 2:
					front.Close()
					continue
				case 6:
					// Leave the SSH handshake waiting for the server banner.
					stalled <- front
					close(connecting)
					return
				}
				back, err := net.Dial("tcp4", "127.0.0.1:2222")
				if err != nil {
					front.Close()
					return
				}
				go func() {
					defer back.Close()
					defer front.Close()
					go io.Copy(front, back)
					io.Copy(back, front)
				}()
				connections <- front
			}
		}()
		defer func() {
			select {
			case conn := <-stalled:
				conn.Close()
			default:
			}
		}()
		const name = "retained-reconnect"
		configFile := proxyConfig(t, proxy)
		launch := exec.CommandContext(ctx, binary, "sh", host, "--name", name, "--live-on", "--no-profile", "--ssh", "-F", configFile)
		var uid string
		destination := filepath.Join(t.TempDir(), "withdrawn")
		runOpenSSHTerminal(t, ctx, launch, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("state=original; printf 'READY_%s=%s\\n' id \"$SSHORE\"\n")
			_, uid, _ = strings.Cut(strings.TrimSpace(ansi.Strip(wait("READY_id="))), "READY_id=")
			if len(uid) != 8 {
				t.Fatalf("expected task ID, got %q", uid)
			}
			// The shell survives a lost SSH connection while the first client is reviewing a copy.
			send("echo data > review-source; sshore cp :review-source ::" + destination + " && review=copied || review=withdrawn\n")
			wait("Approve this request?", true)
			(<-connections).Close()
			wait("Reconnecting")
			send("state=replayed\n")
			wait("Connected " + host + ":" + name)
			send("printf 'STATE_%s_%s\\n' \"$state\" \"$review\"\n")
			wait("STATE_original_withdrawn")
			if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("withdrawn copy destination: %v", err)
			}
			<-connections
			send("\x02d")
			wait("Detached from " + host + ":" + name)
		})
		attach := exec.CommandContext(ctx, binary, "attach", uid, "--ssh", "-F", configFile)
		out, err := runTerminal(t, ctx, attach, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			(<-connections).Close()
			wait("Reconnecting")
			wait("Connected " + host + ":" + name)
			send("printf 'ATTACH_%s\\n' \"$state\"\n")
			wait("ATTACH_original")
			(<-connections).Close()
			wait("Reconnecting")
			select {
			case <-connecting:
			case <-ctx.Done():
				t.Fatal("did not start the reconnect handshake")
			}
			send("\x03")
		})
		var status *exec.ExitError
		if !errors.As(err, &status) || status.ExitCode() != 130 {
			t.Fatalf("cancel reconnect: %v\n%s", err, out)
		}
		runOpenSSHTerminal(t, ctx, command(ctx, "attach", uid), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("printf 'AFTER_CANCEL_%s\\n' \"$state\"\n")
			wait("AFTER_CANCEL_original")
			send("exit\n")
			wait("Exited ")
		})
	})
	scenario("live-on stops when a different task takes the old name", func(t *testing.T, ctx context.Context) {
		proxy, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		first := make(chan net.Conn, 1)
		replaced := make(chan struct{})
		go func() {
			for attempt := 1; ; attempt++ {
				front, err := proxy.Accept()
				if err != nil {
					return
				}
				if attempt == 1 {
					first <- front
				}
				go func() {
					defer front.Close()
					if attempt != 1 {
						select {
						case <-replaced:
						case <-ctx.Done():
							return
						}
					}
					back, err := (&net.Dialer{}).DialContext(ctx, "tcp4", "127.0.0.1:2222")
					if err != nil {
						return
					}
					defer back.Close()
					go io.Copy(front, back)
					_, _ = io.Copy(back, front)
				}()
			}
		}()
		const name = "retained-replaced"
		var replacementID string
		cmd := exec.CommandContext(ctx, binary, "sh", host, "--name", name, "--live-on", "--no-profile", "--ssh", "-F", proxyConfig(t, proxy))
		out, err := runTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			(<-first).Close()
			wait("Reconnecting")
			remoteCLI(t, ctx, "kill", name)
			runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", name, "--live-on", "--no-profile"), func(send func(string), wait terminalWait) {
				wait("Connected " + host + ":" + name)
				send("state=replacement; printf 'STATE_%s\\n' \"$state\"\n")
				wait("STATE_replacement")
				send("\x02d")
				wait("Detached from " + host + ":" + name)
			})
			replacementID = findResource(t, []byte(remoteCLI(t, ctx, "list")), "shell/"+name).ShortID
			if replacementID == "" {
				t.Fatal("replacement task is missing from the host's inventory")
			}
			close(replaced)
			wait("Reconnect stopped")
		})
		if err == nil || !strings.Contains(out, "does not exist") || strings.Count(ansi.Strip(out), "Connected "+host+":"+name) != 1 {
			t.Fatalf("reconnect to missing task: %v\n%s", err, out)
		}
		runOpenSSHTerminal(t, ctx, command(ctx, "attach", replacementID), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("printf 'AFTER_STOP_%s\\n' \"$state\"\n")
			wait("AFTER_STOP_replacement")
			send("exit\n")
			wait("Exited ")
		})
	})
	scenario("SSH disconnect clears forward and mount registrations", func(t *testing.T, ctx context.Context) {
		proxy, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		link, cutLink := context.WithCancel(ctx)
		defer cutLink()
		defer proxy.Close()
		// Only the two fixture tasks use this listener. Cutting their SSH
		// connections leaves the account daemon and the fixture sshd running.
		go func() {
			for {
				front, err := proxy.Accept()
				if err != nil {
					return
				}
				go func() {
					defer front.Close()
					back, err := (&net.Dialer{}).DialContext(link, "tcp4", "127.0.0.1:2222")
					if err != nil {
						return
					}
					defer back.Close()
					defer context.AfterFunc(link, func() { front.Close(); back.Close() })()
					go io.Copy(back, front)
					_, _ = io.Copy(front, back)
				}()
			}
		}()
		configFile := proxyConfig(t, proxy)
		start := func(kind string, args ...string) string {
			t.Helper()
			out := local(t, ctx, append(append([]string{kind}, args...), "--ssh", "-F", configFile)...)
			_, task, found := strings.Cut(string(out), "Started "+kind+"/")
			name, _, _ := strings.Cut(task, ":")
			if !found || name == "" {
				t.Fatalf("missing %s registration: %s", kind, out)
			}
			return kind + "/" + name
		}
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		localPort := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
		listener.Close()
		forwardID := start("forward", host+":2222", ":"+localPort)
		mountID := start("mount", host+":.", ":"+t.TempDir())
		assertInventory(t, ctx, forwardID, true)
		assertInventory(t, ctx, mountID, true)
		tree := string(local(t, ctx, "ps"))
		// An earlier scenario can add the endpoint to the peer label. Check the
		// branch holding these two tasks, regardless of the label's detail.
		branch, forwardBranch, mountBranch := -1, -1, -1
		for i, line := range strings.Split(normalizeTree(tree), "\n") {
			if strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "        ") {
				branch = i
			}
			fields := strings.Fields(line)
			if len(fields) == 0 || !strings.HasPrefix(line, "        ") {
				continue
			}
			switch fields[0] {
			case forwardID:
				forwardBranch = branch
			case mountID:
				mountBranch = branch
			}
		}
		cutLink()
		for {
			list := local(t, ctx, "list")
			if findResource(t, list, forwardID).Identity == "" && findResource(t, list, mountID).Identity == "" {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("disconnected tasks remained registered:\n%s", list)
			case <-time.After(50 * time.Millisecond):
			}
		}
		assertInventory(t, ctx, forwardID, false)
		assertInventory(t, ctx, mountID, false)
		if forwardBranch < 0 || forwardBranch != mountBranch {
			t.Fatalf("mount and forward should share their SSH peer branch:\n%s", tree)
		}
	})
	scenario("control forward on its SSH account", func(t *testing.T, ctx context.Context) {
		probe, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(probe.Addr().(*net.TCPAddr).Port)
		probe.Close()
		// This dedicated fixture account may log in to its own OpenSSH server.
		run(t, ctx, "go", host, "--", "sh", "-c", `ssh-keygen -q -t ed25519 -N '' -f task-id-key && cat task-id-key.pub >> authorized_keys`)
		run(t, ctx, "cp", host+":task-id-key.pub", filepath.Join(t.TempDir(), "public-key"))
		home := strings.TrimSpace(run(t, ctx, "go", host, "--", "printenv", "HOME"))
		out := remoteCLI(t, ctx, "forward", "127.0.0.1:2222", ":"+port, "-p", "2222",
			"--ssh", "-F", "none", "-i", filepath.Join(home, "task-id-key"),
			"-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile="+filepath.Join(home, "task-id-hosts"))
		_, description, _ := strings.Cut(out, "Started forward/")
		name, _, _ := strings.Cut(description, ":")
		if name == "" {
			t.Fatalf("forward did not start: %s", out)
		}
		ref := findResource(t, []byte(remoteCLI(t, ctx, "list")), "forward/"+name)
		if ref.ShortID == "" {
			t.Fatalf("missing identity for remote forward/%s", name)
		}
		remoteCLI(t, ctx, "kill", ref.ShortID)
		if got := findResource(t, []byte(remoteCLI(t, ctx, "list")), "forward/"+name); got.Identity != "" {
			t.Fatalf("remote forward still registered: %+v", got)
		}
	})
	scenario("copy-id preserves existing lines and appends the configured key once", func(t *testing.T, ctx context.Context) {
		// Authentication uses the fixture's separate bootstrap key file.
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir -p ~/.ssh && printf '# prior entry' > ~/.ssh/authorized_keys")
		for range 2 {
			run(t, ctx, "copy-id", host)
		}
		pub, err := os.ReadFile(filepath.Join(fixture, "identity.pub"))
		if err != nil {
			t.Fatal(err)
		}
		want := "# prior entry\n" + strings.Join(strings.Fields(string(pub))[:2], " ") + "\n"
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "cat ~/.ssh/authorized_keys"); got != want {
			t.Fatalf("unexpected authorized_keys: %q", got)
		}
	})
	mount := func(t *testing.T, ctx context.Context, source string, options ...string) string {
		t.Helper()
		point := t.TempDir()
		start := run(t, ctx, append([]string{"mount", host + ":" + source, ":" + point}, options...)...)
		_, task, _ := strings.Cut(start, "Started mount/")
		name, _, _ := strings.Cut(task, ":")
		if name == "" {
			t.Fatalf("missing mount name: %s", start)
		}
		ref := findResource(t, local(t, ctx, "list"), "mount/"+name)
		if ref.ShortID == "" {
			t.Fatalf("missing identity for mount/%s", name)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if out, err := exec.CommandContext(cleanup, binary, "kill", ref.ShortID).CombinedOutput(); err != nil {
				t.Errorf("unmount: %s (%v)", out, err)
				return
			}
			var stat unix.Statfs_t
			if err := unix.Statfs(point, &stat); err != nil || stat.Type == unix.FUSE_SUPER_MAGIC {
				t.Errorf("mountpoint remained active after unmount: %s (%v)", point, err)
			}
		})
		return point
	}
	scenario("mount sends a local directory to the SSH host and unmounts when stopped", func(t *testing.T, ctx context.Context) {
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, "from-client"), []byte("client content"), 0600); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "private")
		if err := os.WriteFile(outside, []byte("outside the export"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(source, "outside")); err != nil {
			t.Fatal(err)
		}
		run(t, ctx, "go", host, "--", "mkdir", "push-mount")
		start := run(t, ctx, "mount", source, host+":push-mount")
		_, task, _ := strings.Cut(start, "Started mount/")
		name, _, _ := strings.Cut(task, ":")
		if name == "" {
			t.Fatalf("missing mount name: %s", start)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, binary, "kill", "mount/"+name).Run()
		})
		ref := findResource(t, local(t, ctx, "list"), "mount/"+name)
		if ref.ShortID == "" {
			t.Fatalf("missing local mount task for %s", name)
		}
		if got := run(t, ctx, "go", host, "--", "cat", "push-mount/from-client"); got != "client content" {
			t.Fatalf("mounted local content: %q", got)
		}
		run(t, ctx, "go", host, "--", "sh", "-c", "if cat push-mount/outside; then exit 1; fi")
		run(t, ctx, "go", host, "--", "sh", "-c", "printf 'host content' > push-mount/from-host")
		requireFile(t, filepath.Join(source, "from-host"), "host content")
		local(t, ctx, "kill", ref.ShortID)
		run(t, ctx, "go", host, "--", "sh", "-c", "test -d push-mount && test ! -e push-mount/from-client")
	})
	scenario("live-on mount reconnects on access after disconnect and kill", func(t *testing.T, ctx context.Context) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		accepted := make(chan net.Conn, 8)
		go func() {
			for {
				front, err := listener.Accept()
				if err != nil {
					return
				}
				select {
				case accepted <- front:
				case <-ctx.Done():
					front.Close()
					return
				}
				go func() {
					defer front.Close()
					back, err := (&net.Dialer{}).DialContext(ctx, "tcp4", "127.0.0.1:2222")
					if err != nil {
						return
					}
					defer back.Close()
					defer context.AfterFunc(ctx, func() { front.Close(); back.Close() })()
					go io.Copy(back, front)
					_, _ = io.Copy(front, back)
				}()
			}
		}()
		nextConnection := func() net.Conn {
			t.Helper()
			select {
			case c := <-accepted:
				return c
			case <-ctx.Done():
				t.Fatal("mount did not open an SSH connection")
				return nil
			}
		}
		requireDormant := func() {
			t.Helper()
			select {
			case connection := <-accepted:
				connection.Close()
				t.Fatal("mount reconnected before access")
			case <-time.After(100 * time.Millisecond):
			}
		}
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir live-mount && printf original > live-mount/file")
		point, err := os.MkdirTemp("", "sshore-live-mount-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, "fusermount3", "-u", point).Run()
			if err := os.Remove(point); err != nil {
				t.Errorf("remove mountpoint: %v", err)
			}
		})
		start := local(t, ctx, "mount", host+":live-mount", ":"+point, "--live-on", "--ssh", "-F", proxyConfig(t, listener))
		_, task, _ := strings.Cut(string(start), "Started mount/")
		name, _, _ := strings.Cut(task, ":")
		ref := findResource(t, local(t, ctx, "list"), "mount/"+name)
		if ref.ShortID == "" {
			t.Fatalf("missing mount task: %s", start)
		}
		first := nextConnection()
		file := filepath.Join(point, "file")
		requireFile(t, file, "original")
		first.Close()
		requireDormant()
		run(t, ctx, "go", host, "--", "sh", "-c", "printf after-disconnect > live-mount/file")
		requireFile(t, file, "after-disconnect")
		second := nextConnection()
		defer second.Close()
		local(t, ctx, "kill", ref.ShortID)
		requireDormant()
		run(t, ctx, "go", host, "--", "sh", "-c", "printf after-kill > live-mount/file")
		requireFile(t, file, "after-kill")
		third := nextConnection()
		defer third.Close()
	})
	scenario("copy writes to a mounted directory and honors its boundaries", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir -p mounted-copy/src && ln -s ../.. mounted-copy/src/outside")
		point := mount(t, ctx, "mounted-copy")
		source := filepath.Join(t.TempDir(), "report.txt")
		if err := os.WriteFile(source, []byte("mounted upload"), 0600); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(point, "src")
		local(t, ctx, "cp", source, target)
		if got := run(t, ctx, "go", host, "--", "cat", "mounted-copy/src/report.txt"); got != "mounted upload" {
			t.Fatalf("remote content: %q", got)
		}
		local(t, ctx, "cp", "-r", "--checksum", source, target)
		readOnly := mount(t, ctx, "mounted-copy", "--read-only")
		for _, rejected := range []string{target, filepath.Join(target, "outside", "escape.txt"), filepath.Join(readOnly, "denied.txt")} {
			if out, err := exec.CommandContext(ctx, binary, "cp", source, rejected).CombinedOutput(); err == nil {
				t.Fatalf("unexpected copy to %s: %s", rejected, out)
			}
		}
		run(t, ctx, "go", host, "--", "sh", "-c", "test ! -e escape.txt && test ! -e mounted-copy/denied.txt")
	})
	scenario("mount paths start shells and programs in the corresponding SSH directory", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "mkdir", "-p", "mount-project/source files")
		point := t.TempDir()
		// The alias only exists in this config. Later commands run outside its directory.
		cmd := exec.CommandContext(ctx, binary, "mount", host+":mount-project", ":"+point, "-F", "ssh_config")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("mount project: %v\n%s", err, out)
		}
		_, details, _ := strings.Cut(string(out), "Started mount/")
		name, _, found := strings.Cut(details, ":")
		if !found || name == "" {
			t.Fatalf("missing mount task: %s", out)
		}
		t.Cleanup(func() {
			if name != "" {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = exec.CommandContext(cleanup, binary, "kill", name).Run()
			}
		})
		local(t, ctx, "go", point+":", "--", "sh", "-c", `test "$PWD" = "$HOME/mount-project" && test "$(id -un)" = sshore-fixture`)
		child := filepath.Join(point, "source files")
		build := exec.CommandContext(ctx, binary, "go", ".:", "--", "sh", "-c", `test "$PWD" = "$HOME/mount-project/source files" && test "$(id -un)" = sshore-fixture`)
		build.Dir = child
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("run from mounted working directory: %v\n%s", err, out)
		}
		runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, binary, "sh", child+":", "--name", "mounted-shell", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":mounted-shell")
			send("test \"$PWD\" = \"$HOME/mount-project/source files\" && printf 'remote_%s\\n' directory\n")
			wait("remote_directory")
			send("exit\n")
			wait("Exited " + host + ":mounted-shell")
		})
		local(t, ctx, "kill", name)
		name = ""
		// The ordinary local directory still exists after unmount.
		if out, err := exec.CommandContext(ctx, binary, "go", point+":", "--", "true").CombinedOutput(); err == nil {
			t.Fatalf("stale mount path launched a program: %s", out)
		}
	})
	scenario("mount uses default paths without a terminal", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "printf mount-default > mount-default-marker")
		out := run(t, ctx, "mount", host+":", ":", "--read-only", "-v")
		_, description, _ := strings.Cut(out, "Started mount/")
		name, _, _ := strings.Cut(description, ":")
		if name == "" || !strings.Contains(out, "Negotiated kex=") {
			t.Fatalf("mount startup or SSH diagnostics missing: %s", out)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, binary, "kill", name).Run()
		})
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		point := filepath.Join(home, "mnt", name)
		requireFile(t, filepath.Join(point, "mount-default-marker"), "mount-default")
		local(t, ctx, "kill", name)

	})
	scenario("mount refuses a missing root or an ordinary file", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "printf file > mount-invalid-root-file")
		for _, remote := range []string{"mount-invalid-root-missing", "mount-invalid-root-file"} {
			point := t.TempDir()
			if out, err := command(ctx, "mount", host+":"+remote, point).CombinedOutput(); err == nil {
				t.Fatalf("mounted invalid root %q: %s", remote, out)
			}
			var stat unix.Statfs_t
			if err := unix.Statfs(point, &stat); err != nil || stat.Type == unix.FUSE_SUPER_MAGIC {
				t.Fatalf("unexpected mountpoint after rejecting %q: %v", remote, err)
			}
		}
	})
	scenario("mount keeps open handles across replacement", func(t *testing.T, ctx context.Context) {
		// An open handle keeps referring to the original file after the path is
		// replaced. A new open of that path must see the replacement.
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir mount-source && printf original > mount-source/target")
		point := mount(t, ctx, "mount-source")
		target, replacement := filepath.Join(point, "target"), filepath.Join(point, "replacement")
		old, err := os.Open(target)
		if err != nil {
			t.Fatal(err)
		}
		defer old.Close()
		if err := os.WriteFile(replacement, []byte("updated"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, target); err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(old); err != nil || string(got) != "original" {
			t.Fatalf("open handle followed the replacement: %q (%v)", got, err)
		}
		requireFile(t, target, "updated")
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "cat mount-source/target"); got != "updated" {
			t.Fatalf("mount did not publish the replacement: %q", got)
		}
	})
	scenario("mount reads writes appends and truncates mixed data with compression", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir mount-io")
		point := mount(t, ctx, "mount-io")
		file := filepath.Join(point, "payload")
		checkData := func(want []byte) {
			t.Helper()
			got, err := os.ReadFile(file)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("mounted payload: got %d bytes with SHA-256 %x, want %d bytes with SHA-256 %x (%v)",
					len(got), sha256.Sum256(got), len(want), sha256.Sum256(want), err)
			}
		}
		// Cross raw and compressed block boundaries through the native mount.
		data := bytes.Repeat([]byte("sshore-mount\n"), 32768)
		rand.Read(data[64<<10 : 128<<10])
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		checkData(data)
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString("appended"); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		checkData(append(data, "appended"...))
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(file, 128<<10); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("%x", sha256.Sum256(data[:128<<10]))
		if got := strings.Fields(run(t, ctx, "go", host, "--", "sh", "-c", "sha256sum mount-io/payload")); len(got) != 2 || got[0] != want {
			t.Fatalf("remote payload after truncate: %v, want SHA-256 %s", got, want)
		}
	})
	scenario("mount creates lists renames and deletes directories", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir mount-dirs")
		point := mount(t, ctx, "mount-dirs")
		nested, renamed := filepath.Join(point, "nested"), filepath.Join(point, "renamed")
		if err := os.Mkdir(nested, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nested, "file"), []byte("nested content"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(nested, renamed); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(point)
		if err != nil || len(entries) != 1 || entries[0].Name() != "renamed" || !entries[0].IsDir() {
			t.Fatalf("mount directory after rename: %v (%v)", entries, err)
		}
		if got := run(t, ctx, "go", host, "--", "sh", "-c", "cat mount-dirs/renamed/file"); got != "nested content" {
			t.Fatalf("remote renamed file: %q", got)
		}
		if err := os.Remove(filepath.Join(renamed, "file")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(renamed); err != nil {
			t.Fatal(err)
		}
		run(t, ctx, "go", host, "--", "sh", "-c", "test -z \"$(ls -A mount-dirs)\"")
	})
	scenario("mount observes remote changes and rejects escaping symlinks", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir mount-remote && printf before > mount-remote/current && "+
			"ln -s current mount-remote/inside && ln -s ../outside mount-remote/outside")
		point := mount(t, ctx, "mount-remote")
		inside := filepath.Join(point, "inside")
		if entries, err := os.ReadDir(point); err != nil || len(entries) != 3 {
			t.Fatalf("initial mount listing: %v (%v)", entries, err)
		}
		// Listing attributes can satisfy lookup for a regular file. A subsequent
		// lookup of a symlink must still report the link itself.
		link, err := os.Lstat(inside)
		if err != nil || link.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("lookup of listed symlink: %v (%v)", link, err)
		}
		requireFile(t, inside, "before")
		if _, err := os.Readlink(filepath.Join(point, "outside")); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("read escaping symlink: %v, want permission denied", err)
		}
		run(t, ctx, "go", host, "--", "sh", "-c", "printf after > mount-remote/new && "+
			"mv mount-remote/new mount-remote/current && mkdir mount-remote/added")
		deadline := time.Now().Add(3 * time.Second)
		// The listing was warmed above and lives for five seconds without a
		// notification. The mount should see the change before that expiry.
		for {
			got, readErr := os.ReadFile(inside)
			entries, listErr := os.ReadDir(point)
			added := slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == "added" && e.IsDir() })
			if readErr == nil && string(got) == "after" && listErr == nil && added {
				break
			} else if time.Now().After(deadline) {
				t.Fatalf("remote changes through mount: file %q (%v), listing %v (%v)", got, readErr, entries, listErr)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	scenario("mount read only denies changes", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir mount-ro && printf preserved > mount-ro/file")
		point := mount(t, ctx, "mount-ro", "--read-only")
		file := filepath.Join(point, "file")
		requireFile(t, file, "preserved")
		if err, want := os.WriteFile(file, []byte("changed"), 0600), unix.EROFS; !errors.Is(err, want) {
			t.Errorf("write on read-only mount: %v, want %v", err, want)
		}
		if err := os.Mkdir(filepath.Join(point, "new"), 0700); !errors.Is(err, unix.EROFS) {
			t.Errorf("mkdir on read-only mount: %v, want %v", err, unix.EROFS)
		}
		requireFile(t, file, "preserved")
	})
	scenario("kill validates the list and continues after a busy mount", func(t *testing.T, ctx context.Context) {
		run(t, ctx, "go", host, "--", "sh", "-c", "mkdir batch-stop && printf data > batch-stop/file")
		startMount := func() (name, point string) {
			t.Helper()
			point = t.TempDir()
			out := run(t, ctx, "mount", host+":batch-stop", ":"+point)
			_, details, _ := strings.Cut(out, "Started mount/")
			name, _, _ = strings.Cut(details, ":")
			if name == "" {
				t.Fatalf("missing mount name: %s", out)
			}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = exec.CommandContext(cleanup, binary, "kill", name).Run()
			})
			return name, point
		}
		busy, busyPoint := startMount()
		free, freePoint := startMount()
		holder, err := os.Open(filepath.Join(busyPoint, "file"))
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Close()

		if out, err := exec.CommandContext(ctx, binary, "kill", free, "missing-batch-task").CombinedOutput(); err == nil ||
			!strings.Contains(string(out), "missing-batch-task") {
			t.Fatalf("unknown batch target: %v\n%s", err, out)
		}
		requireFile(t, filepath.Join(freePoint, "file"), "data")

		if out, err := exec.CommandContext(ctx, binary, "kill", busy, free).CombinedOutput(); err == nil ||
			!strings.Contains(string(out), busy) || !strings.Contains(string(out), "Ended "+free) {
			t.Fatalf("partial batch outcome: %v\n%s", err, out)
		}
		requireFile(t, filepath.Join(busyPoint, "file"), "data")
		if _, err := os.Stat(filepath.Join(freePoint, "file")); !os.IsNotExist(err) {
			t.Fatalf("second mount should have been stopped: %v", err)
		}
		if err := holder.Close(); err != nil {
			t.Fatal(err)
		}
		out := local(t, ctx, "kill", busy, busy)
		if strings.Count(string(out), "Ended "+busy) != 1 {
			t.Fatalf("duplicate target should be stopped once:\n%s", out)
		}
	})

	cleanRemote := func(t *testing.T, endpoint string) {
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, binary, append([]string{"kill", strings.TrimPrefix(endpoint, host+":")}, ssh...)...).Run()
		})
	}
	scenario("kill stops one or more shells through their saved account route", func(t *testing.T, ctx context.Context) {
		names := []string{"kill-batch-first", "kill-batch-second", "kill-single"}
		for _, name := range names {
			cleanRemote(t, host+":"+name)
			runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", name, "--no-profile"), func(send func(string), wait terminalWait) {
				wait("Connected " + host + ":" + name)
				send("\x02d")
				wait("Detached from " + host + ":" + name)
			})
		}
		out := local(t, ctx, "kill", names[0], names[1])
		for _, name := range names[:2] {
			if !strings.Contains(string(out), "Ended "+name) {
				t.Fatalf("missing result for %s:\n%s", name, out)
			}
		}
		if out := local(t, ctx, "kill", names[2]); !strings.Contains(string(out), "Ended shell "+names[2]) {
			t.Fatalf("missing result for single task:\n%s", out)
		}
		if tree := string(local(t, ctx, "pstree")); slices.ContainsFunc(names, func(name string) bool { return strings.Contains(tree, name) }) {
			t.Fatalf("ended remote shells remained visible:\n%s", tree)
		}
	})

	scenario("ps shows the launching shell on both sides of a remote login", func(t *testing.T, ctx context.Context) {
		const source, target = "ps-source", "ps-target"
		parent := exec.CommandContext(ctx, binary, "sh", "--name", source, "--no-profile", "--no-login")
		runOpenSSHTerminal(t, ctx, parent, func(send func(string), wait terminalWait) {
			wait("Connected :" + source)
			send("sshore sh " + host + " --name " + target + " --no-profile -F " + config + "\n")
			wait("Connected " + host + ":" + target)

			tree := string(local(t, ctx, "ps"))
			lines := strings.Split(normalizeTree(tree), "\n")
			if len(lines) < 4 || lines[0] != hostname+" (this machine)" ||
				!strings.Contains(lines[1], " ("+source+")  R") ||
				!strings.HasPrefix(lines[2], "        "+hostname+" ("+host) ||
				!strings.Contains(lines[3], " ("+target+")  R") {
				t.Fatalf("remote shell should be under its launcher:\n%s", tree)
			}
			_, launcher, _ := strings.Cut(lines[1], "shell/")
			launcher, _, _ = strings.Cut(launcher, " ")

			// The remote daemon knows the direct launcher's ID, even though it
			// cannot read the launching account's local task registry.
			send("sshore ps\n")
			wait(hostname + " (client)")
			wait("╰── shell/" + launcher)
			wait("    ╰── " + hostname + " (this machine)")
			wait("* (" + target + ")  R")
			send("sshore detach\n")
			wait("Detached from " + host + ":" + target)
			tree = string(local(t, ctx, "ps"))
			if !strings.Contains(tree, "\n"+hostname+" ("+host) ||
				!strings.Contains(tree, " ("+target+")  T") {
				t.Fatalf("detached shell should have its own host branch:\n%s", tree)
			}
			send("exit\n")
			wait("No shell attached.")
			wait("sshore on ", true)
			send("exit\r")
		})
		cleanRemote(t, host+":"+target)
	})
	scenario("remote program exit and cached inventory", func(t *testing.T, ctx context.Context) {
		const name = "program-inventory"
		const argument = "private fixture argument"
		// The host title can show an address only when the alias names a single
		// endpoint. Other scenarios deliberately route fixture-alias through a proxy.
		const inventoryHost = "inventory-host"
		cleanRemote(t, inventoryHost+":"+name)
		cmd := command(ctx, "go", "-t", inventoryHost, "--name", name, "--", "/bin/sh", "-c",
			"read -r start; printf 'ARG=%s\\n' \"$1\"; read -r reply; exit 23", "fixture", argument)
		out, err := runTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected ")
			beforeOutput := time.Now()
			send("\n")
			wait("ARG=" + argument)
			if root := os.Getenv("SSHORE_STATE_DIR"); root != "" {
				path := filepath.Join(root, "connections", "participation.db")
				// The program was silent until prompted. Only its live stream can
				// advance this observation while the same attachment remains open.
				deadline := time.Now().Add(3 * time.Second)
				for {
					db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
					if err != nil {
						t.Fatal(err)
					}
					var seen time.Time
					err = db.View(func(tx *bolt.Tx) error {
						b := tx.Bucket([]byte("participation-v2"))
						if b == nil {
							return nil
						}
						return b.ForEach(func(_, data []byte) error {
							var row struct {
								Name      string
								ChangedAt time.Time
							}
							if err := json.Unmarshal(data, &row); err != nil {
								return err
							}
							if row.Name == name {
								seen = row.ChangedAt
							}
							return nil
						})
					})
					db.Close()
					if err != nil {
						t.Fatal(err)
					}
					if seen.After(beforeOutput) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("terminal output did not refresh the open attachment")
					}
					time.Sleep(25 * time.Millisecond)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), name) || strings.Contains(string(data), argument) {
					t.Fatal("unexpected program details in participation state")
				}
			}
			remoteList := remoteCLI(t, ctx, "list")
			if !strings.HasPrefix(remoteList, "HOST (") || !strings.Contains(remoteList, argument) {
				t.Fatalf("unexpected managing account inventory:\n%s", remoteList)
			}
			localList := string(local(t, ctx, "list"))
			if !strings.Contains(localList, "HOST  "+inventoryHost+"  sshore-fixture@127.0.0.1:2222 (") ||
				!strings.Contains(localList, name) || !strings.Contains(localList, "seen ") ||
				strings.Contains(localList, "on "+inventoryHost) || strings.Contains(localList, argument) {
				t.Fatalf("unexpected cached program details:\n%s", localList)
			}
			tree := string(local(t, ctx, "ps"))
			if !strings.HasPrefix(tree, hostname+" (this machine)\n") ||
				!strings.Contains(normalizeTree(tree), "    "+hostname+" ("+inventoryHost) {
				t.Fatalf("expected the remote hostname under the direct client in the tree:\n%s", tree)
			}
			send("\n")
			wait("Now in: calling terminal")
		})
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 23 {
			t.Fatalf("expected program exit status 23: %v\n%s", err, out)
		}
		assertInventory(t, ctx, "run/"+name, false)
		if out, err := command(ctx, "kill", name).CombinedOutput(); err == nil || !strings.Contains(string(out), "unknown task "+name) {
			t.Fatalf("exited program remained selectable by name: %v\n%s", err, out)
		}
	})
	scenario("remote refresh removes a vanished detached task from selection", func(t *testing.T, ctx context.Context) {
		const name = "vanished-root"
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", name, "--no-profile", "--no-login"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("\x02d")
			wait("Detached from ")
		})
		assertInventory(t, ctx, "shell/"+name, true)
		remoteCLI(t, ctx, "kill", name)
		// The origin still has the cached task until it reconnects.
		assertInventory(t, ctx, "shell/"+name, true)
		// A fresh connection receives the remote daemon's current hosted shells.
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "refresh-root", "--no-profile", "--no-login"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":refresh-root")
			assertInventory(t, ctx, "shell/"+name, false)
			if out, err := command(ctx, "kill", name).CombinedOutput(); err == nil || !strings.Contains(string(out), "unknown task "+name) {
				t.Fatalf("detached history supplied a vanished task: %v\n%s", err, out)
			}
			send("exit\n")
		})
	})
	scenario("detach reports unconfirmed input and the shell can be reattached", func(t *testing.T, ctx context.Context) {
		const name = "blocked-input"
		cleanRemote(t, host+":"+name)
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", name, "--no-profile", "--no-login"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			// Fill the PTY while the program holds it open without reading.
			// The control connection must still be able to confirm detach.
			send("stty -icanon -echo; printf 'INPUT_%s\\n' ready; exec sleep 60\n")
			wait("INPUT_ready")
			send(strings.Repeat("x", 32<<10) + "\x02d")
			wait("Input delivery unconfirmed")
			wait("Detached from " + host + ":" + name)
		})
		runOpenSSHTerminal(t, ctx, command(ctx, "attach", name), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("\x02d")
			wait("Detached from " + host + ":" + name)
		})
	})

	scenario("declining shutdown preserves the detached root", func(t *testing.T, ctx context.Context) {
		endpoint := host + ":resume"
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", strings.TrimPrefix(endpoint, host+":"), "--live-on", "--no-profile", "--no-login"), func(send func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			send("\x02d")
			wait("Detached from ")
		})
		cleanRemote(t, endpoint)
		attach := func(input string, markers ...string) {
			t.Helper()
			cmd := command(ctx, "attach", strings.TrimPrefix(endpoint, host+":"))
			runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
				wait("Connected ")
				send(input)
				for _, marker := range markers {
					wait(marker)
				}
			})
		}
		attach("export SSHORE_FIXTURE=retained\n\x02d", "Detached from")
		cancelShutdown := command(ctx, "kill", "--all", host)
		cancelShutdown.Stdin = strings.NewReader("n\n")
		if out, err := cancelShutdown.CombinedOutput(); err == nil || !strings.Contains(string(out), "cancelled; no tasks ended") {
			t.Fatalf("declined shutdown: %s (%v)", out, err)
		}
		attach("printf 'VALUE=%s:%s\\n' \"$(id -un)\" \"$SSHORE_FIXTURE\"\nexit\n",
			"VALUE=sshore-fixture:retained", "Exited ")

	})

	scenario("task ID keeps its SSH route when the host default changes", func(t *testing.T, ctx context.Context) {
		const name = "original-route"
		data, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		second := filepath.Join(t.TempDir(), "second-config")
		if err := os.WriteFile(second, data, 0600); err != nil {
			t.Fatal(err)
		}
		cleanRemote(t, host+":"+name)
		_, err = runTerminal(t, ctx, command(ctx, "sh", host, "--name", name, "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("printf 'ROUTE_%s=%.8s\\n' id \"$SSHORE\"\n")
			_, uid, _ := strings.Cut(strings.TrimSpace(ansi.Strip(wait("ROUTE_id="))), "ROUTE_id=")
			if len(uid) != 8 {
				t.Fatalf("invalid task ID %q", uid)
			}
			runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, binary, "sh", host, "--name", "new-default", "--no-profile", "--ssh", "-F", second), func(send func(string), wait terminalWait) {
				wait("Connected " + host + ":new-default")
				send("exit\n")
			})
			// Only the original route still works. The active task has no detach history.
			if err := os.Remove(second); err != nil {
				t.Fatal(err)
			}
			local(t, ctx, "kill", uid)
			wait("Exited ")
		})
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
	})
	scenario("remote IDs resume and missing IDs fail", func(t *testing.T, ctx context.Context) {
		root := host + ":resume-root"
		cleanRemote(t, root)
		const marker = "RESUME_ID="
		const report = "printf 'RESUME_%s=%.8s\\n' ID \"$SSHORE\"\n"
		var id string
		runOpenSSHTerminal(t, ctx, command(ctx, "shell", host, "--name", strings.TrimPrefix(root, host+":"), "--no-profile", "--no-login"), func(send func(string), wait terminalWait) {
			wait("Connected " + root)
			send(report)
			_, id, _ = strings.Cut(strings.TrimSpace(ansi.Strip(wait(marker))), marker)
			if len(id) != 8 {
				t.Fatalf("could not read remote shell ID: %q", id)
			}

			send("\x02d")
			wait("Detached from " + root)
		})
		tree := string(local(t, ctx, "ps"))
		_, remoteTree, found := strings.Cut(tree, "\n"+hostname+" ("+host)
		if !found || !strings.Contains(remoteTree, "shell/"+id+" (resume-root)  T") {
			t.Fatalf("independent remote shell is missing from its host root:\n%s", tree)
		}
		if findResource(t, local(t, ctx, "list"), "shell/resume-root").Identity == "" {
			t.Fatal("detached shell is missing from list")
		}
		const missing = "ffffffff"
		if out, err := exec.CommandContext(ctx, binary, "attach", missing).CombinedOutput(); err == nil || !strings.Contains(string(out), "unknown shell ID") {
			t.Fatalf("unknown shell ID was accepted: %v\n%s", err, out)
		}
		// Verbosity must retain the saved SSH configuration when resuming by ID.
		runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, binary, "attach", id, "-v"), func(send func(string), wait terminalWait) {
			wait("Negotiated kex=")
			wait("Connected " + root)
			send(report)
			wait(marker + id)
			send("exit\n")
		})
	})
	scenario("a local child inherits its launch context and returns the terminal to its parent", func(t *testing.T, ctx context.Context) {
		parent := exec.CommandContext(ctx, binary, "shell", "--name", "local-parent", "--no-profile")
		parent.Dir = t.TempDir()
		runOpenSSHTerminal(t, ctx, parent, func(send func(string), wait terminalWait) {
			wait("Connected :local-parent")
			send("mkdir child-dir; export CHILD_MARK=from-parent; sshore sh :./child-dir --name local-child --no-profile; launch_status=$?\n")
			wait("Connected :local-child")
			send("printf 'CHILD_%s=%s:%s\\n' context \"$CHILD_MARK\" \"${PWD##*/}\"\n")
			wait("CHILD_context=from-parent:child-dir")
			// A live ancestor cannot become this child's target. The invoking
			// command receives failure once this terminal is back in the child.
			send("sshore attach local-parent; printf 'SWITCH_%s=%s\\n' status \"$?\"\n")
			wait("SWITCH_status=1")
			send("exit\n")
			wait("Connected :local-parent")
			send("printf 'LAUNCH_%s=%s\\n' status \"$launch_status\"\n")
			wait("LAUNCH_status=0")
			// A program that exits immediately still completed its terminal handoff.
			send("sshore go -t --name quick-child -- printf 'ARG_%s=[%s]\\n' value 'two words'; quick_status=$?\n")
			wait("ARG_value=[two words]")
			wait("Connected :local-parent")
			send("printf 'QUICK_%s=%s\\n' status \"$quick_status\"\n")
			wait("QUICK_status=0")
			send("exit\n")
			wait("sshore on local>", true)
			send("exit\n")
		})
	})
	scenario("same host switches reuse task endpoints and preserve parent ownership", func(t *testing.T, ctx context.Context) {
		root := host + ":scoped-root"
		cleanRemote(t, root)
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", strings.TrimPrefix(root, host+":"), "--no-profile", "--no-login"), func(send func(string), wait terminalWait) {
			wait("Connected " + root)
			// Separate fixture accounts have distinct identities and share the system hostname.
			send("sshore ps\n")
			wait(hostname + " (client)")
			wait("╰── " + hostname + " (this machine)")
			wait("* (scoped-root)  R")
			send("sshore sh --name scoped-child --no-profile\n")
			wait("Connected " + host + ":scoped-child")
			// A grandchild on this daemon uses the original client's SSH connection.
			send("sshore sh --name scoped-grandchild --no-profile\n")
			wait("Connected " + host + ":scoped-grandchild")
			// An ancestor already owns this tree. Failed entry must return input to the grandchild.
			send("sshore attach scoped-root; printf 'HANDOFF_%s=%s\\n' status \"$?\"\n")
			wait("HANDOFF_status=1")
			send("exit\n")
			wait("Connected " + host + ":scoped-child")
			send("printf 'CHILD_%s=%s\\n' id \"$SSHORE\"\n")
			_, uid, _ := strings.Cut(strings.TrimSpace(ansi.Strip(wait("CHILD_id="))), "CHILD_id=")
			if len(uid) != 8 {
				t.Fatalf("expected child task ID, got %q", uid)
			}
			send("export SSHORE_SCOPE_TEST=retained; printf 'SCOPE_%s=%s\\n' state \"$SSHORE_SCOPE_TEST\"\n")
			wait("SCOPE_state=retained")
			send("sshore d 3m\n")
			wait("Connected " + root)
			if tree := remoteCLI(t, ctx, "ps"); !strings.HasPrefix(tree, hostname+"\n") && !strings.HasPrefix(tree, hostname+" (this machine)\n") || !strings.Contains(tree, " (scoped-root)  R") || !strings.Contains(tree, " (scoped-child)  T") {
				t.Fatalf("hosted tree lost its local root or detached child:\n%s", tree)
			}
			// Knowing the full task ID on the same account does not grant
			// the parent's reserved terminal.
			out, err := runTerminal(t, ctx, command(ctx, "attach", uid), func(func(string), terminalWait) {})
			if err == nil || !strings.Contains(string(out), "from its parent") {
				t.Fatalf("independent client could enter the child: %v\n%s", err, out)
			}
			send("sshore a scoped-child\n")
			wait("Connected " + host + ":scoped-child")
			send("printf 'SCOPE_%s=%s\\n' resumed \"$SSHORE_SCOPE_TEST\"\n")
			wait("SCOPE_resumed=retained")
			send("exit\n")
			wait("Connected " + root)
			send("exit\n")
			wait("Now in: calling terminal")
		})
	})
	scenario("a nested SSH client detaches and resumes an independent remote session", func(t *testing.T, ctx context.Context) {
		child := host + ":build"
		cleanRemote(t, child)
		quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
		parent := exec.CommandContext(ctx, binary, "shell", "--name", "dev", "--no-profile", "--no-login")
		const report = "printf 'BUILD_%s=%s:%s:%.8s\\n' state \"$$\" \"$SSHORE_BUILD\" \"$SSHORE\"\n"
		var recorded string
		runOpenSSHTerminal(t, ctx, parent, func(send func(string), wait terminalWait) {
			wait("Connected :dev")
			send("sshore shell " + host + " --name build --no-profile --no-login --ssh -F " + quote(config) + "\n")
			wait("Connected " + child)
			send("export SSHORE_BUILD=retained; " + report)
			const marker = "BUILD_state="
			line := ansi.Strip(wait(marker))
			_, state, _ := strings.Cut(strings.TrimSpace(line), marker)
			pid, remainder, _ := strings.Cut(state, ":")
			value, childID, _ := strings.Cut(remainder, ":")
			if number, err := strconv.Atoi(pid); err != nil || number <= 0 || value != "retained" || len(childID) != 8 {
				t.Fatalf("unexpected remote shell state: %q", line)
			}
			recorded = marker + state
			// The calling shell keeps its foreground attachment while its client runs.
			if tree := string(local(t, ctx, "ps")); !strings.Contains(tree, "(dev)  R") {
				t.Fatalf("calling shell lost its terminal:\n%s", tree)
			}
			send("sshore detach\n")
			wait("Detached from " + child)
			send("sshore attach " + childID + "\n")
			wait("Connected " + child)
			send(report)
			wait(recorded)
			send("\x02\x02d")
			wait("Detached from " + child)
			send("exit\n")
			wait("Exited :dev")
			wait("No shell attached.")
			send("exit\r")
		})
		runOpenSSHTerminal(t, ctx, command(ctx, "attach", strings.TrimPrefix(child, host+":")), func(send func(string), wait terminalWait) {
			wait("Connected " + child)
			send(report)
			wait(recorded)
			send("exit\n")
			wait("Exited " + child)
			wait("Now in: calling terminal")
		})
	})
	scenario("an SSH login started on a hosted shell returns to that shell", func(t *testing.T, ctx context.Context) {
		stop := exec.CommandContext(ctx, binary, "kill", "--all")
		stop.Stdin = strings.NewReader("yes\n")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Fatalf("stop previous fixture daemon: %v\n%s", err, out)
		}
		account, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		outer := host + ":hosted-outer"
		inner := "127.0.0.1:hosted-inner"
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "hosted-outer", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + outer)
			// The key path uses the initiating account’s home. The fixture SSH
			// server acts as the destination for both independent logins.
			send("export OUTER_MARK=original; sshore sh 127.0.0.1 --name hosted-inner --no-profile --ssh -p 2222 -i ~/nested-key -o UserKnownHostsFile=" + filepath.Join(fixture, "known_hosts") + "\n")
			wait("Connected " + inner)
			if _, err := os.Stat(filepath.Join(account.HomeDir, ".sshore", "daemon", "daemon.json")); !os.IsNotExist(err) {
				t.Fatalf("outgoing SSH login started a local daemon: %v", err)
			}
			send("exit 7\n")
			wait("Exited " + inner)
			send("printf 'RETURN_%s=%s:%s\\n' shell \"$OUTER_MARK\" \"$?\"\n")
			wait("RETURN_shell=original:7")
			send("exit\n")
			wait("Exited " + outer)
		})
	})
	scenario("nested exit explains retained roots", func(t *testing.T, ctx context.Context) {
		build, child := host+":nested-build", host+":saved-child"
		cleanRemote(t, child)
		cleanRemote(t, build)
		quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
		parent := exec.CommandContext(ctx, binary, "sh", "--name", "panel-dev", "--no-profile", "--no-login")
		runOpenSSHTerminal(t, ctx, parent, func(send func(string), wait terminalWait) {
			wait("Connected :panel-dev")
			send("sshore sh " + host + " --name nested-build --no-profile --no-login --ssh -F " + quote(config) + "\n")
			wait("Connected " + build)
			send("sshore sh --name saved-child --no-profile --no-login\n")
			wait("Connected " + child)
			send("export SSHORE_PANEL_CHECK=kept; sshore detach\n")
			wait("Connected " + build)
			send("exit\n")
			wait("Exited " + build + " (code 0)")
			wait("Now in: calling terminal")
			wait("Pinned shells become independent roots")
			wait("(saved-child) · pinned indefinitely")
			send("exit\n")
			wait("Now in: local console")
			wait("No shell attached.")
			send("exit\r")
		})
		runOpenSSHTerminal(t, ctx, command(ctx, "attach", strings.TrimPrefix(child, host+":")), func(send func(string), wait terminalWait) {
			wait("Connected " + child)
			send("printf 'SAVED_%s=%s\n' state \"$SSHORE_PANEL_CHECK\"\nexit\n")
			wait("SAVED_state=kept")
			wait("Exited " + child)
			wait("Now in: calling terminal")
			wait("No pinned shells remain from this subtree.")
		})
	})

	scenario("terminal streams are single use and close with their session", func(t *testing.T, ctx context.Context) {
		var uid string
		cmd := exec.CommandContext(ctx, binary, "sh", "--name", "stream-owner", "--live-on", "--no-profile")
		runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected :stream-owner")
			send("printf 'STREAM_%s=%s\\n' id \"$SSHORE\"\n")
			_, identity, _ := strings.Cut(ansi.Strip(wait("STREAM_id=")), "STREAM_id=")
			uid = strings.TrimPrefix(strings.TrimSpace(identity), "task:")
			send("\x02d")
			wait("No shell attached.")
			send("exit\r")
		})
		if len(uid) != 8 {
			t.Fatalf("missing task ID: %q", uid)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, binary, "kill", uid).Run()
		})
		account, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(account.HomeDir, ".sshore", "daemon", "daemon.json"))
		if err != nil {
			t.Fatal(err)
		}
		var daemon struct{ UID, Address, Token, Version string }
		if err := json.Unmarshal(data, &daemon); err != nil {
			t.Fatal(err)
		}
		if len(daemon.UID) != 32 || daemon.UID == uid {
			t.Fatal("the daemon and its registered shell must have distinct IDs")
		}
		// Use the authenticated account endpoint and bind every stream to the
		// same full task ID, just as a regular frontend does.
		type terminalReply struct {
			Type     string
			Token    string
			Instance uint32
		}
		open := func(request map[string]any) (net.Conn, *bufio.Reader, terminalReply) {
			t.Helper()
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp4", daemon.Address)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, "http://"+daemon.Address+"/tasks/"+uid+"/open", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+daemon.Token)
			req.Header.Set("Sshore-Version", daemon.Version)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "sshore-stream")
			if err := req.Write(c); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(c)
			resp, err := http.ReadResponse(reader, req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("task stream upgrade returned %s", resp.Status)
			}
			request["software_version"] = daemon.Version
			if err := json.NewEncoder(c).Encode(request); err != nil {
				t.Fatal(err)
			}
			line, err := reader.ReadBytes('\n')
			if err != nil {
				t.Fatal(err)
			}
			var reply terminalReply
			if err := json.Unmarshal(line, &reply); err != nil {
				t.Fatal(err)
			}
			return c, reader, reply
		}
		offer := func() (net.Conn, *bufio.Reader, string) {
			t.Helper()
			c, reader, reply := open(map[string]any{"type": "terminal_open"})
			if reply.Type != "terminal_ready" || reply.Token == "" {
				t.Fatal("terminal stream was not offered")
			}
			return c, reader, reply.Token
		}
		terminal, output, token := offer()
		attach := map[string]any{"type": "attach", "action": "existing", "token": token, "term": "xterm", "cols": 100, "rows": 25}
		control, _, ready := open(attach)
		instance, err := strconv.ParseUint(uid, 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		if ready.Type != "ready" || ready.Instance != uint32(instance) {
			t.Fatalf("attach returned %q for shell %q, wanted %08x", ready.Type, uid, ready.Instance)
		}
		if _, _, reply := open(attach); reply.Type != "fatal" {
			t.Fatal("the terminal offer was accepted twice")
		}
		if _, err := io.WriteString(terminal, "printf 'LEASE_%s\\n' active\n"); err != nil {
			t.Fatal(err)
		}
		for {
			line, err := output.ReadString('\n')
			if err != nil {
				t.Fatalf("original attachment lost its stream: %v", err)
			}
			if strings.Contains(line, "LEASE_active") {
				break
			}
		}
		_ = control.Close()
		if _, err := io.Copy(io.Discard, output); err != nil {
			t.Fatalf("terminal stream stayed open after control disconnected: %v", err)
		}
		pending, unused, _ := offer()
		local(t, ctx, "kill", uid)
		// An unclaimed stream closes on task completion before its offer times out.
		_ = pending.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := unused.ReadByte(); !errors.Is(err, io.EOF) {
			t.Fatalf("pending terminal stream outlived its task: %v", err)
		}
	})

	detachLocalShell := func(t *testing.T, ctx context.Context, name string) string {
		t.Helper()
		var id string
		runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, binary, "sh", "--name", name, "--live-on", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected :" + name)
			send("printf 'LOCAL_%s=%s\\n' session \"$SSHORE\"\r")
			line := strings.TrimSpace(ansi.Strip(wait("LOCAL_session=")))
			_, id, _ = strings.Cut(line, "LOCAL_session=")
			send("\x02d")
			wait("No shell attached.")
			send("exit\r")
		})
		if len(id) != 8 {
			t.Fatalf("unexpected session ID %q", id)
		}
		return id
	}
	scenario("live tasks remain visible when the history database is locked", func(t *testing.T, ctx context.Context) {
		const name = "listed-without-history"
		id := detachLocalShell(t, ctx, name)
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, binary, "kill", id).Run()
		})
		root := os.Getenv("SSHORE_STATE_DIR")
		connections := filepath.Join(root, "connections")
		if err := os.MkdirAll(connections, 0700); err != nil {
			t.Fatal(err)
		}
		lock, err := os.OpenFile(filepath.Join(root, "history.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		lock.Close()
		db, err := bolt.Open(filepath.Join(connections, "participation.db"), 0600, &bolt.Options{Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		// Another process holds the history database open for writing. The
		// listing should still show the detached shell owned by the daemon.
		out, err := exec.CommandContext(ctx, binary, "list").CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
			!strings.Contains(string(out), name) || !strings.Contains(string(out), "inventory incomplete") {
			t.Fatalf("expected live task and a history error, got %v\n%s", err, out)
		}
	})
	scenario("shutdown confirmation rejects a replacement task", func(t *testing.T, ctx context.Context) {
		// Confirmation applies to the tasks in the preview. Reusing a name
		// between preview and confirmation must leave the replacement alive.
		const name = "replaceable"
		first := detachLocalShell(t, ctx, name)
		var replacement string
		out, err := runTerminal(t, ctx, exec.CommandContext(ctx, binary, "kill", "--all"), func(send func(string), wait terminalWait) {
			wait(name)
			wait("[y/N]", true)
			local(t, ctx, "kill", first)
			replacement = detachLocalShell(t, ctx, name)
			send("y\n")
			wait("tasks changed; review again")
		})
		if err == nil || first == replacement {
			t.Fatalf("stale confirmation affected the replacement (%s → %s): %v\n%s", first, replacement, err, out)
		}
		if out, err := exec.CommandContext(ctx, binary, "kill", first).CombinedOutput(); err == nil {
			t.Fatalf("the retired task ID still accepts a kill: %s", out)
		}
		local(t, ctx, "kill", replacement)
	})

	scenario("stopping the daemon process cleans up its detached shell", func(t *testing.T, ctx context.Context) {
		stop := exec.CommandContext(ctx, binary, "kill", "--all")
		stop.Stdin = strings.NewReader("yes\n")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Fatalf("stop previous fixture daemon: %v\n%s", err, out)
		}
		daemon := exec.CommandContext(ctx, binary, "daemon")
		pidFile := filepath.Join(t.TempDir(), "shell-pid")
		out, err := runTerminal(t, ctx, daemon, func(_ func(string), wait terminalWait) {
			wait("Daemon running.")
			shell := exec.CommandContext(ctx, binary, "sh", "--name", "signal-test", "--live-on", "--no-profile")
			shell.Env = append(shell.Environ(), "SSHORE_SIGNAL_TEST_PIDFILE="+pidFile)
			runOpenSSHTerminal(t, ctx, shell, func(send func(string), wait terminalWait) {
				wait("Connected :signal-test")
				send("printf '%s' \"$$\" > \"$SSHORE_SIGNAL_TEST_PIDFILE\"; printf 'shell-%s\\n' ready\r")
				wait("shell-ready")
				send("\x02d")
				wait("No shell attached.")
				send("exit\r")
			})
			// The process handle belongs to the daemon this scenario started.
			if err := daemon.Process.Signal(unix.SIGTERM); err != nil {
				t.Fatalf("signal fixture daemon: %v", err)
			}
		})
		if err != nil {
			t.Fatalf("daemon did not complete shutdown: %v\n%s", err, out)
		}
		data, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(data))
		if err != nil || pid < 2 {
			t.Fatalf("invalid fixture shell PID %q", data)
		}
		if err := unix.Kill(pid, 0); !errors.Is(err, unix.ESRCH) {
			t.Fatalf("fixture shell %d still exists after daemon shutdown: %v", pid, err)
		}
		if out := local(t, ctx, "kill", "--all"); !strings.Contains(string(out), "No account daemon is running.") {
			t.Fatalf("daemon did not release its account endpoint:\n%s", out)
		}
	})
	scenario("a daemon crash retires old session IDs before a name can be reused", func(t *testing.T, ctx context.Context) {
		stop := exec.CommandContext(ctx, binary, "kill", "--all")
		stop.Stdin = strings.NewReader("yes\n")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Fatalf("stop previous fixture daemon: %v\n%s", err, out)
		}
		const name = "crash-restart"

		daemon := exec.CommandContext(ctx, binary, "daemon")
		var old string
		_, err := runTerminal(t, ctx, daemon, func(_ func(string), wait terminalWait) {
			wait("Daemon running.")
			old = detachLocalShell(t, ctx, name)
			if err := daemon.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		})
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("fixture daemon exit: %v", err)
		}
		if out := local(t, ctx, "list"); strings.Contains(string(out), name) {
			t.Fatalf("listed a session from the crashed daemon:\n%s", out)
		}
		replacement := detachLocalShell(t, ctx, name)
		if replacement == old {
			t.Fatal("replacement reused the old session ID")
		}
		if out, err := exec.CommandContext(ctx, binary, "attach", old).CombinedOutput(); err == nil || !strings.Contains(string(out), "unknown shell ID") {
			t.Fatalf("retired session ID was still selectable: %v\n%s", err, out)
		}
		local(t, ctx, "kill", replacement)
	})
	scenario("local reset asks before clearing state on an idle account", func(t *testing.T, ctx context.Context) {
		root := os.Getenv("SSHORE_STATE_DIR")
		connections := filepath.Join(root, "connections")
		if err := os.MkdirAll(connections, 0700); err != nil {
			t.Fatal(err)
		}
		history := filepath.Join(connections, "participation.db")
		db, err := bolt.Open(history, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		userFile := filepath.Join(root, "unrelated.txt")
		if err := os.WriteFile(userFile, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		decline := exec.CommandContext(ctx, binary, "kill", "--all", "--reset")
		decline.Stdin = strings.NewReader("n\n")
		if out, err := decline.CombinedOutput(); err == nil || !strings.Contains(string(out), "[y/N]") {
			t.Fatalf("declined reset: %v\n%s", err, out)
		}
		if _, err := os.Stat(history); err != nil {
			t.Fatalf("history after declined reset: %v", err)
		}
		confirm := exec.CommandContext(ctx, binary, "kill", "--all", "--reset")
		confirm.Stdin = strings.NewReader("y\n")
		if out, err := confirm.CombinedOutput(); err != nil {
			t.Fatalf("confirmed reset: %v\n%s", err, out)
		}
		if _, err := os.Stat(history); !os.IsNotExist(err) {
			t.Fatalf("history remains after reset: %v", err)
		}
		requireFile(t, userFile, "fixture")
	})
	scenario("remote reset confirms once and clears each reviewed release", func(t *testing.T, ctx context.Context) {
		const oldName = "reset-old-release"
		const newName = "reset-new-release"
		newer := filepath.Join(fixture, "sshore-other")
		startDetached := func(executable, name string) {
			t.Helper()
			args := append([]string{"sh", host, "--name", name, "--no-profile"}, ssh...)
			runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, executable, args...), func(send func(string), wait terminalWait) {
				wait("Connected " + host + ":" + name)
				send("\x02d")
				wait("Detached from " + host + ":" + name)
				send("exit\n")
			})
		}
		// Installing an older version does not clean up a newer deployment.
		startDetached(newer, newName)
		stop := exec.CommandContext(ctx, newer, "kill", "--all")
		stop.Stdin = strings.NewReader("yes\n")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Fatalf("stop new local daemon: %v\n%s", err, out)
		}
		startDetached(binary, oldName)

		root := deploymentRoot(t)
		checkFiles := remoteCheck(t, ctx)
		foreign := ".sshore/clients/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/0.0.0"
		broken := root + "/0.0.9"
		checkFiles("umask 077; mkdir -p " + foreign + " " + broken +
			"; touch " + foreign + "/sshore; printf '#!/bin/sh\nexit 23\n' > " + broken + "/sshore; chmod 700 " + broken + "/sshore")

		reset := func(answer string) (string, error) {
			t.Helper()
			args := append([]string{"kill", host, "--all", "--reset"}, ssh...)
			cmd := exec.CommandContext(ctx, newer, args...)
			cmd.Stdin = strings.NewReader(answer + "\n")
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		if out, err := reset("n"); err == nil || strings.Count(out, "[y/N]") != 1 ||
			strings.Contains(out, oldName) || strings.Contains(out, newName) ||
			!strings.Contains(out, "0.0.0") || !strings.Contains(out, "0.0.1") {
			t.Fatalf("declined multi-release reset: %v\n%s", err, out)
		}
		checkFiles("test -x " + root + "/0.0.0/sshore && test -x " + root + "/0.0.1/sshore")

		if out, err := reset("y"); err == nil || strings.Count(out, "[y/N]") != 1 ||
			!strings.Contains(out, "0.0.9 retained") {
			t.Fatalf("multi-release reset with a failed review: %v\n%s", err, out)
		}
		checkFiles("test ! -e " + root + "/0.0.0/sshore && test ! -e " + root +
			"/0.0.1/sshore && test -e " + broken + "/sshore && test -e " + foreign + "/sshore")
	})
}

// Outstanding requests receive replies in reverse order. Empty, ordinary and
// maximum-sized packets exercise message boundaries and both buffer sizes.
func checkUDPExchange(t *testing.T, service *net.UDPConn, dest *net.UDPAddr) {
	t.Helper()
	payloads := [][]byte{{}, bytes.Repeat([]byte{0x5a}, 1400), bytes.Repeat([]byte{0xa5}, 65507)}
	clients := make([]*net.UDPConn, len(payloads))
	senders := make([]*net.UDPAddr, len(payloads))
	buf := make([]byte, 65535)
	service.SetDeadline(time.Now().Add(4 * time.Second))
	for i, payload := range payloads {
		client, err := net.DialUDP("udp4", nil, dest)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		clients[i] = client
		client.SetDeadline(time.Now().Add(4 * time.Second))
		if _, err = client.Write(payload); err != nil {
			t.Fatal(err)
		}
		n, addr, err := service.ReadFromUDP(buf)
		if err != nil || !bytes.Equal(buf[:n], payload) {
			t.Fatalf("request %d: %d bytes, %v", i, n, err)
		}
		senders[i] = addr
	}
	for i := len(senders) - 1; i >= 0; i-- {
		if _, err := service.WriteToUDP(payloads[i], senders[i]); err != nil {
			t.Fatal(err)
		}
	}
	for i, client := range clients {
		n, err := client.Read(buf)
		if err != nil || !bytes.Equal(buf[:n], payloads[i]) {
			t.Fatalf("reply %d: %d bytes, %v", i, n, err)
		}
	}
}

func runOpenSSHTerminal(t *testing.T, ctx context.Context, cmd *exec.Cmd, run func(send func(string), wait terminalWait)) {
	t.Helper()
	if transcript, err := runTerminal(t, ctx, cmd, run); err != nil {
		t.Fatalf("terminal client: %v\n%s", err, transcript)
	}
}

func runTerminal(t *testing.T, ctx context.Context, cmd *exec.Cmd, run func(send func(string), wait terminalWait)) (string, error) {
	t.Helper()
	cmd.Env = append(cmd.Environ(), "NO_COLOR=")
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	stop := context.AfterFunc(ctx, func() { terminal.Close() })
	defer stop()
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	transcript := terminalDialogue(t, terminal, run)
	return transcript, cmd.Wait()
}
