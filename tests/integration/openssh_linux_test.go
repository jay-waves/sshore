//go:build integration && linux

package tests_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	bolt "go.etcd.io/bbolt"
	cryptossh "golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

func tunnelAddress(t *testing.T, output string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	addr, err := netip.ParseAddr(strings.TrimSpace(lines[len(lines)-1]))
	if err != nil || !netip.MustParsePrefix("127.9.0.0/16").Contains(addr) {
		t.Fatalf("missing virtual address: %q", output)
	}
	return addr.String()
}

func TestOpenSSH(t *testing.T) {
	binary := os.Getenv("SSHO_TEST_OPENSSH")
	if binary == "" {
		t.Skip("run in the disposable Alpine OpenSSH fixture")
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
Host real-ip-fixture
    HostName 198.18.0.2
    Port 2223
    User sshore-fixture
    IdentityFile %q
    StrictHostKeyChecking yes
    UserKnownHostsFile %q
    Ciphers ^aes128-ctr
    PreferredAuthentications gssapi-with-mic,publickey,password
Host real-ip-other-fixture
    HostName 198.18.0.6
    Port 2224
    User sshore-fixture
    IdentityFile %q
    StrictHostKeyChecking yes
    UserKnownHostsFile %q
    Ciphers ^aes128-ctr
    PreferredAuthentications gssapi-with-mic,publickey,password
Match final all
    Port 2222
    GSSAPIAuthentication yes

`, filepath.Join(fixture, "identity"), filepath.Join(fixture, "known_hosts"), filepath.Join(fixture, "identity"), filepath.Join(fixture, "known_hosts"), filepath.Join(fixture, "identity"), filepath.Join(fixture, "known_hosts"))), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := []string{"-F", config}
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
	remoteCLI := func(t *testing.T, ctx context.Context, args ...string) string {
		t.Helper()
		return run(t, ctx, append([]string{"sh", host, "--", "ssho"}, args...)...)
	}
	local := func(t *testing.T, ctx context.Context, args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}
	t.Run("daemon replaces an HTTP-era locator before publishing endpoints", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		home := t.TempDir()
		if err := os.Chmod(home, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SSHO_HOME", home)
		daemonDir := filepath.Join(home, "daemon")
		if err := os.MkdirAll(daemonDir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(daemonDir, "daemon.json")
		legacy := map[string]any{
			"UID": "legacy-http-daemon", "ManagerPID": 9876, "Directory": home,
			"Address": "127.0.0.1:12345", "Token": strings.Repeat("a", 64), "Version": "0.0.1",
		}
		data, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, binary, "daemon")
		terminal, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		defer terminal.Close()
		processDone := make(chan error, 1)
		go func() { processDone <- cmd.Wait() }()
		finished := false
		defer func() {
			if !finished {
				_ = cmd.Process.Kill()
				<-processDone
			}
		}()
		deadline := time.Now().Add(5 * time.Second)
		type daemonLocator struct {
			UID, ControlAddress, DataAddress string
			Token                            string
			ProtocolVersion                  uint32
		}
		var current daemonLocator
		for time.Now().Before(deadline) {
			data, readErr := os.ReadFile(path)
			var candidate daemonLocator
			if readErr == nil && json.Unmarshal(data, &candidate) == nil {
				current = candidate
				if current.ControlAddress != "" {
					break
				}
			}
			select {
			case err := <-processDone:
				finished = true
				output, _ := io.ReadAll(terminal)
				t.Fatalf("daemon exited before publishing endpoints: %v\n%s", err, output)
			default:
			}
			time.Sleep(20 * time.Millisecond)
		}
		validEndpoint := func(address string) bool {
			host, port, err := net.SplitHostPort(address)
			n, parseErr := strconv.Atoi(port)
			return err == nil && parseErr == nil && host == "127.0.0.1" && n > 0 && n <= 65535
		}
		if current.UID == "" || current.UID == legacy["UID"] ||
			!validEndpoint(current.ControlAddress) || !validEndpoint(current.DataAddress) ||
			len(current.Token) != 64 || current.ProtocolVersion != sshio.ControlProtocolVersion {
			t.Fatalf("daemon did not replace legacy locator with current endpoints: %+v", current)
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-processDone:
			finished = true
			if err != nil {
				t.Fatalf("daemon shutdown after locator check: %v", err)
			}
		case <-ctx.Done():
			t.Fatalf("daemon shutdown after locator check: %v", ctx.Err())
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("daemon left its locator after shutdown: %v", err)
		}
	})
	type resourceRef struct {
		ID, Identity string
		ShortID      string
	}
	findResource := func(t *testing.T, out []byte, id string) resourceRef {
		t.Helper()
		kind, name, _ := strings.Cut(id, "/")
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && (fields[1] == "("+name+")" && fields[2] == kind || fields[0] == name && fields[1] == kind) {
				return resourceRef{ID: id, Identity: fields[0], ShortID: fields[0]}
			}
		}
		return resourceRef{}
	}
	assertInventory := func(t *testing.T, ctx context.Context, id string, present bool) {
		t.Helper()
		list := local(t, ctx, "pslist")
		if listed := findResource(t, list, id).Identity != ""; listed != present {
			t.Fatalf("task %s present=%v, list:\n%s", id, present, list)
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
	scenario("managed shells replace inherited session variables", func(t *testing.T, ctx context.Context) {
		check := func(t *testing.T, cmd *exec.Cmd, endpoint, home string) {
			t.Helper()
			runOpenSSHTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
				wait("Connected " + endpoint)
				send("printf 'MANAGED_%s=%s|%s|%s|%s|%s\\n' env \"$SSHO_ID\" \"$SSHO_HOME\" " +
					"\"${SSHO-unset}\" \"${SSHO_STATE_DIR-unset}\" \"$SSHO_ENV_TEST\"\n")
				line := strings.TrimSpace(ansi.Strip(wait("MANAGED_env=")))
				_, values, _ := strings.Cut(line, "MANAGED_env=")
				id, environment, _ := strings.Cut(values, "|")
				if _, err := strconv.ParseUint(id, 16, 32); err != nil || len(id) != 8 || id == "bbbbbbbb" ||
					environment != home+"|unset|unset|retained" {
					t.Fatalf("unexpected managed environment: %q", values)
				}
				send("exit\n")
				wait("Exited " + endpoint)
				if strings.HasPrefix(endpoint, ":") {
					wait("No shell attached.")
					wait("ssho>", true)
					send("exit\r")
				}
			})
		}
		t.Run("local", func(t *testing.T) {
			home := filepath.Clean(os.Getenv("SSHO_HOME"))
			cmd := exec.CommandContext(ctx, binary, "sh", "--name", "environment-local", "--no-profile", "--no-login")
			cmd.Env = append(cmd.Environ(), "SSHO_ID=bbbbbbbb", "SSHO=cccccccc",
				"SSHO_HOME="+home+"/.", "SSHO_STATE_DIR=stale", "SSHO_ENV_TEST=retained")
			check(t, cmd, ":environment-local", home)
		})
		t.Run("hosted", func(t *testing.T) {
			cmd := command(ctx, "sh", host, "--name", "environment-hosted", "--no-profile", "--no-login")
			check(t, cmd, host+":environment-hosted", "/home/sshore-fixture/.ssho")
		})
	})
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

	scenario("SSH trust, configuration, and disabled forwarding", func(t *testing.T, ctx context.Context) {
		cmd := command(ctx, "sh", "-p", "2222", "-i", filepath.Join(fixture, "identity"), host, "--", "printf", "<%s>", "a b.txt", "", "--help")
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
		untrusted := exec.CommandContext(ctx, binary, "sh", host, "-F", config, "-o", "UserKnownHostsFile="+knownHosts,
			"--", "printf", "unexpected")
		if out, err := untrusted.CombinedOutput(); err == nil || !strings.Contains(string(out), "key mismatch") || strings.Contains(string(out), "unexpected") {
			t.Fatalf("untrusted host: %s (%v)", out, err)
		}
		forwarding := exec.CommandContext(ctx, binary, "sh", host, "-L18889:localhost:18890", "-F", config, "--", "printf", "forwarding-check")
		output, err := forwarding.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "SSH option -L is disabled") {
			t.Fatalf("forwarding should be rejected before connecting: %s (%v)", output, err)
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
		cmd := exec.CommandContext(ctx, binary, "sh", host, "-v", "-F", config, "--", "printf", "payload")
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
		cmd = exec.CommandContext(ctx, binary, "sh", host, "-v", "-F", config,
			"-o", "PubkeyAuthentication=no", "--", "printf", "unexpected")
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
		writeEditor := command(ctx, "sh", host, "--", "sh", "-c", "cat > echo-editor.sh")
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
			args := []string{"sh", host}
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
		// Pipe mode preserves binary input and returns after SSH stdin EOF.
		// The forced PTY below also preserves bytes with translation disabled.
		data := bytes.Repeat([]byte{0xff, 0, 'z', '\n'}, 8<<10)
		tail := make([]byte, 8<<10)
		if _, err := rand.Read(tail); err != nil {
			t.Fatal(err)
		}
		data = append(data, tail...)
		cmd := command(ctx, "sh", host, "--", "cat")
		cmd.Stdin = bytes.NewReader(data)
		if got, err := cmd.Output(); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("program stdout returned %d of %d bytes, %v", len(got), len(data), err)
		}
		// Disable PTY output translation to check the exact binary payload.
		cmd = command(ctx, "sh", host, "-tt", "--", "sh", "-c",
			`stty -opost && printf '\377BEGIN' && head -c 24576 /dev/zero && printf 'END\377'`)
		want := append([]byte("\xffBEGIN"), make([]byte, 24576)...)
		want = append(want, "END\xff"...)
		if got, err := cmd.Output(); err != nil || !bytes.Contains(got, want) {
			t.Fatalf("redirected terminal returned %d bytes, %v", len(got), err)
		}
	})

	scenario("stats collects a compact overview locally and over SSH", func(t *testing.T, ctx context.Context) {
		check := func(args []string, output string) {
			for _, field := range []string{"OS", "UP", "CPU", "MEM"} {
				if !strings.Contains(output, field) {
					t.Fatalf("stats %v omitted %s:\n%s", args, field, output)
				}
			}
		}
		check([]string{"stats"}, string(local(t, ctx, "stats")))
		check([]string{"stats", host}, run(t, ctx, "stats", host))
	})
	scenario("lsof selects TCP by default and UDP with a protocol suffix locally and over SSH", func(t *testing.T, ctx context.Context) {
		udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer udp.Close()
		port := strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)
		localRow := []string{"UDP", port, "127.0.0.1", strconv.Itoa(os.Getpid())}
		for _, remote := range []bool{false, true} {
			for _, protocol := range []string{"tcp", "udp"} {
				args := []string{"lsof"}
				destination := host
				if protocol == "udp" {
					if remote {
						destination += ":udp"
					} else {
						destination = ":udp"
					}
				}
				if remote {
					args = append(args, destination)
				} else if protocol == "udp" {
					args = append(args, destination)
				}
				cmd := exec.CommandContext(ctx, binary, args...)
				if remote {
					cmd = command(ctx, args...)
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
				if protocol == "tcp" && !tcp || protocol == "udp" && !listedUDP || ownedUDP != (protocol == "udp" && !remote) {
					t.Fatalf("wrong listeners for %v:\n%s", cmd.Args, table)
				}
			}
		}
	})
	scenario("lsof inside an attached shell can be piped on the remote host", func(t *testing.T, ctx context.Context) {
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "port-list", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":port-list")
			send("ssho lsof | awk '$1 == \"TCP\" && $2 == 2222 {print \"REMOTE_PORT=\" $2}'\n")
			wait("REMOTE_PORT=2222")
			send("exit\n")
		})
	})
	scenario("sudo ssho lsof sees listener owners in a managed shell", func(t *testing.T, ctx context.Context) {
		udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer udp.Close()
		port := udp.LocalAddr().(*net.UDPAddr).Port
		owner := fmt.Sprintf(" | awk '$1 == \"UDP\" && $2 == %d {print \"PORT_\" \"OWNER=\" $4}'\n", port)
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "sudo-port-list", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":sudo-port-list")
			send("sudo ssho lsof | awk '$1 == \"TCP\" && $2 == 2222 {print \"TCP_\" \"PORT=\" $2}'\n")
			wait("TCP_PORT=2222")
			// The SSH account shares this loopback but cannot inspect the test process.
			send("ssho lsof :udp" + owner)
			wait("PORT_OWNER=-")
			send("sudo ssho lsof :udp" + owner)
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
			wait("ssho>", true)
			send("sh \":" + folder + "\"\r")
			wait("Connected :")
			send("pwd\n")
			wait(folder)
			send("exit\n")
			wait("No shell attached.")
			wait("ssho>", true)
			send("exit\r")
		})
	})
	scenario("client mount local exports its home under its hostname", func(t *testing.T, ctx context.Context) {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"n", "N", ".SSHO"} {
			path := filepath.Join(home, name)
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatalf("create case-sensitive export fixture %q: %v", path, err)
			}
			t.Cleanup(func() { _ = os.Remove(path) })
		}
		marker, err := os.CreateTemp(home, ".ssho-mount-marker-")
		if err != nil {
			t.Fatal(err)
		}
		markerName := filepath.Base(marker.Name())
		if _, err := marker.WriteString("exported-client-home"); err != nil {
			t.Fatal(err)
		}
		if err := marker.Close(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(marker.Name()) })
		hostname, err := os.Hostname()
		if err != nil || hostname == "" {
			t.Fatalf("client hostname: %q, %v", hostname, err)
		}
		var mountID string
		t.Cleanup(func() {
			if mountID != "" {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = exec.CommandContext(cleanup, binary, "kill", mountID).Run()
			}
		})
		output := run(t, ctx, "mount", "local", host)
		_, started, ok := strings.Cut(output, "Started mount/")
		if ok {
			mountID, _, _ = strings.Cut(strings.TrimSpace(started), ":")
		}
		if mountID == "" {
			t.Fatalf("missing exported resource identity: %s", output)
		}
		remoteHome := strings.TrimSpace(run(t, ctx, "sh", host, "--", "sh", "-c", "printf '%s' \"$HOME\""))
		remoteRoot := filepath.Join(remoteHome, "n", hostname)
		remotePath := filepath.Join(remoteRoot, markerName)
		out := run(t, ctx, "sh", host, "--", "cat", remotePath)
		if string(out) != "exported-client-home" {
			t.Fatalf("read exported client file %q: %q", remotePath, out)
		}
		entries := strings.Fields(string(run(t, ctx, "sh", host, "--", "ls", "-A", remoteRoot)))
		foundMarker, foundManaged, foundCaseVariants := false, false, false
		for _, entry := range entries {
			foundMarker = foundMarker || entry == markerName
			foundManaged = foundManaged || entry == "n" || entry == ".ssho"
			foundCaseVariants = foundCaseVariants || entry == "N" || entry == ".SSHO"
		}
		if !foundMarker || foundManaged || !foundCaseVariants {
			t.Fatalf("exported home entries = %v, want marker and case-sensitive entries, without managed directories", entries)
		}
		listing := local(t, ctx, "pslist")
		listed := findResource(t, listing, "mount/"+mountID).Identity
		if listed == "" {
			t.Fatalf("client inventory omitted mount task %s:\n%s", mountID, listing)
		}
		if listed != mountID {
			t.Fatalf("mount identity = %s, want UID %s", listed, mountID)
		}
		stopped := string(local(t, ctx, "kill", listed))
		if !strings.Contains(stopped, "Unmounted mount/"+listed+".") {
			t.Fatalf("kill output omitted mount ID %s:\n%s", listed, stopped)
		}
		assertInventory(t, ctx, "mount/"+mountID, false)
		mountID = ""

		// A project directory named n is ordinary data outside the home export.
		project := t.TempDir()
		if err := os.WriteFile(filepath.Join(project, "n"), []byte("project"), 0600); err != nil {
			t.Fatal(err)
		}
		output = run(t, ctx, "mount", "local:"+project, host)
		_, started, _ = strings.Cut(output, "Started mount/")
		mountID, _, _ = strings.Cut(strings.TrimSpace(started), ":")
		if mountID == "" {
			t.Fatalf("missing project mount identity: %s", output)
		}
		if got := run(t, ctx, "sh", host, "--", "cat", filepath.Join(remoteRoot, "n")); got != "project" {
			t.Fatalf("read exported project file: %q", got)
		}
	})
	scenario("reverse tunnel routes to the selected client address", func(t *testing.T, ctx context.Context) {
		listener, err := net.Listen("tcp4", "127.0.0.3:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		port := listener.Addr().(*net.TCPAddr).Port
		accepted := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				_, err = io.WriteString(conn, "reverse-client-marker\n")
				_ = conn.Close()
			}
			accepted <- err
		}()
		var resource string
		t.Cleanup(func() {
			if resource != "" {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = exec.CommandContext(cleanup, binary, "kill", resource).Run()
			}
		})
		output := run(t, ctx, "tunnel", "local:127.0.0.3", host, "--name", "reverse-tcp")
		_, started, ok := strings.Cut(output, "Started tunnel/")
		if ok {
			resource, _, _ = strings.Cut(strings.TrimSpace(started), ":")
		}
		if resource == "" {
			t.Fatalf("missing reverse tunnel task identity: %s", output)
		}
		remoteCommand := fmt.Sprintf("printf '' | nc -w 3 %s %d", tunnelAddress(t, output), port)
		if output := run(t, ctx, "sh", host, "--", "sh", "-c", remoteCommand); !strings.Contains(output, "reverse-client-marker") {
			t.Fatalf("remote reverse flow returned %q", output)
		}
		listing := local(t, ctx, "pslist")
		listed := findResource(t, listing, "tunnel/"+resource).Identity
		if listed == "" {
			t.Fatalf("client inventory omitted reverse tunnel task %s:\n%s", resource, listing)
		}
		if listed == resource {
			t.Fatalf("user alias %s replaced the task ID", resource)
		}
		local(t, ctx, "kill", listed)
		assertInventory(t, ctx, "tunnel/"+resource, false)
		resource = ""
		select {
		case err := <-accepted:
			if err != nil {
				t.Fatal("local service did not receive the reverse flow:", err)
			}
		case <-ctx.Done():
			t.Fatal("local service did not receive the reverse flow:", ctx.Err())
		}
	})
	scenario("mount publishes root and home paths and enforces read-only access", func(t *testing.T, ctx context.Context) {
		const marker = ".ssho-import-home-marker"
		run(t, ctx, "sh", host, "--", "sh", "-c", "printf imported-home > "+marker)
		remoteHostname := strings.TrimSpace(run(t, ctx, "sh", host, "--", "hostname"))
		if remoteHostname == "" {
			t.Fatal("remote host did not report a hostname")
		}
		remoteHome := strings.TrimSpace(run(t, ctx, "sh", host, "--", "sh", "-c", "printf '%s' \"$HOME\""))
		if !filepath.IsAbs(remoteHome) {
			t.Fatalf("remote home %q is not absolute", remoteHome)
		}
		remoteHomeParts := strings.TrimPrefix(filepath.Clean(remoteHome), string(filepath.Separator))
		output := run(t, ctx, "mount", host, "local", "--read-only")
		lines := strings.Split(strings.TrimSpace(output), "\n")
		mountpoint := strings.TrimSpace(lines[len(lines)-1])
		wantSuffix := filepath.Join("n", remoteHostname)
		if !strings.HasSuffix(filepath.Clean(mountpoint), wantSuffix) {
			t.Fatalf("import path %q does not end in %q", mountpoint, wantSuffix)
		}
		_, started, _ := strings.Cut(output, "Started mount/")
		task, _, ok := strings.Cut(started, ":")
		if !ok || task == "" {
			t.Fatalf("missing mount task identity: %s", output)
		}
		task = strings.TrimSpace(task)
		var childTask string
		t.Cleanup(func() {
			for _, name := range []string{task, childTask} {
				if name == "" {
					continue
				}
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = exec.CommandContext(cleanup, binary, "kill", name).Run()
				cancel()
			}
		})
		if got, err := os.ReadFile(filepath.Join(mountpoint, remoteHomeParts, marker)); err != nil || string(got) != "imported-home" {
			t.Fatalf("read imported home marker %q: %v", got, err)
		}
		if err := os.WriteFile(filepath.Join(mountpoint, remoteHomeParts, marker), []byte("changed"), 0600); err == nil {
			t.Fatal("read-only mount allowed writing the remote marker")
		}
		runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, binary, "sh", ":", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected :")
			send("printf 'HOME=%s\\nHOST=%s\\n' \"$FIXTURE_ALIAS_HOME\" \"$FIXTURE_ALIAS\"\n")
			wait("HOME=" + filepath.Join(mountpoint, remoteHomeParts))
			wait("HOST=" + mountpoint)
			send("exit\n")
			wait("ssho>", true)
			send("exit\r")
		})
		remoteChild := filepath.Join(remoteHome, fmt.Sprintf(".ssho-nested-mount-%d", os.Getpid()))
		run(t, ctx, "sh", host, "--", "mkdir", "-p", remoteChild)
		childAttempt := command(ctx, "mount", host+":"+remoteChild)
		if output, err := childAttempt.CombinedOutput(); err == nil || !strings.Contains(string(output), "already has a broader mount") {
			t.Fatalf("child mount while its parent was active: %v\n%s", err, output)
		}
		if _, err := os.ReadDir(filepath.Join(mountpoint, "root")); !os.IsPermission(err) {
			t.Fatalf("remote account should not be able to list /root: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(mountpoint, remoteHomeParts, marker)); err != nil || string(got) != "imported-home" {
			t.Fatalf("parent mount did not survive the refused child: %q (%v)", got, err)
		}
		local(t, ctx, "kill", task)
		task = ""
		childOutput := run(t, ctx, "mount", host+":~")
		_, childStarted, _ := strings.Cut(childOutput, "Started mount/")
		childTask, _, _ = strings.Cut(childStarted, ":")
		childTask = strings.TrimSpace(childTask)
		if childTask == "" {
			t.Fatalf("missing nested mount task identity: %s", childOutput)
		}
		parentOutput := run(t, ctx, "mount", host)
		_, parentStarted, _ := strings.Cut(parentOutput, "Started mount/")
		parentTask, _, _ := strings.Cut(parentStarted, ":")
		parentTask = strings.TrimSpace(parentTask)
		if parentTask == "" {
			t.Fatalf("missing replacement parent mount task identity: %s", parentOutput)
		}
		assertInventory(t, ctx, "mount/"+childTask, false)
		if got, err := os.ReadFile(filepath.Join(mountpoint, remoteHomeParts, marker)); err != nil || string(got) != "imported-home" {
			t.Fatalf("replacement parent mount marker: %q (%v)", got, err)
		}
		task = parentTask
	})
	scenario("default tunnel exposes loopback at a virtual address without changing host routes", func(t *testing.T, ctx context.Context) {
		virtualIP := tunnelAddress(t, run(t, ctx, "tunnel", "real-ip-fixture"))
		if _, err := net.InterfaceByName("ssho-tun"); err == nil {
			t.Fatal("eBPF import created a TUN adapter")
		}
		home := os.Getenv("SSHO_HOME")
		if got, err := os.Stat(filepath.Join(home, "state", "network-addresses.json")); !os.IsNotExist(err) {
			t.Fatalf("tunnel created legacy virtual address state (%v, %v)", got, err)
		}
		listing := string(local(t, ctx, "pslist"))
		taskID := ""
		if !slices.ContainsFunc(strings.Split(listing, "\n"), func(line string) bool {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[1] == "tunnel" && strings.Contains(line, virtualIP) {
				taskID = fields[0]
				return true
			}
			return false
		}) {
			t.Fatalf("task list omitted the tunnel and its virtual address:\n%s", listing)
		}
		if taskID == "" {
			t.Fatalf("task list omitted the tunnel ID:\n%s", listing)
		}
		peerRoute, err := exec.CommandContext(ctx, "ip", "route", "show", virtualIP+"/32").CombinedOutput()
		if err != nil || strings.TrimSpace(string(peerRoute)) != "" {
			t.Fatalf("tunnel added a peer host route: %q (%v)", peerRoute, err)
		}
		active := true
		defer func() {
			if active {
				local(t, ctx, "kill", taskID)
			}
		}()
		conn, err := net.DialTimeout("tcp4", net.JoinHostPort(virtualIP, "2223"), 5*time.Second)
		if err != nil {
			t.Fatal("connect to SSH peer through default tunnel:", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		banner, err := bufio.NewReader(conn).ReadString('\n')
		_ = conn.Close()
		if err != nil || !strings.HasPrefix(banner, "SSH-") {
			t.Fatalf("SSH peer service returned %q: %v", banner, err)
		}
		local(t, ctx, "kill", taskID)
		active = false
		staleRoute, err := exec.CommandContext(ctx, "ip", "route", "show", virtualIP+"/32").CombinedOutput()
		if err != nil || strings.TrimSpace(string(staleRoute)) != "" {
			t.Fatalf("tunnel left a host route: %q (%v)", staleRoute, err)
		}
		reset := exec.CommandContext(ctx, binary, "kill", "--all", "--reset")
		reset.Stdin = strings.NewReader("y\n")
		if out, err := reset.CombinedOutput(); err != nil {
			t.Fatalf("reset after tunnel import: %v\n%s", err, out)
		}
	})
	scenario("one Linux worker isolates hosts and target IPs and shares an address across protocols", func(t *testing.T, ctx context.Context) {
		peers := []struct {
			host, address, port, taskID string
		}{
			{"real-ip-fixture", "", "2223", ""},
			{"real-ip-fixture:198.18.0.2", "", "2223", ""},
			{"real-ip-other-fixture:198.18.0.6", "", "2224", ""},
		}
		active := make(map[string]bool, len(peers))
		defer func() {
			for _, peer := range peers {
				if active[peer.host] {
					local(t, ctx, "kill", peer.taskID)
				}
			}
		}()
		for i := range peers {
			peer := &peers[i]
			output := run(t, ctx, "tunnel", peer.host, "local")
			peer.address = tunnelAddress(t, output)
			for _, other := range peers[:i] {
				if peer.address == other.address {
					t.Fatalf("shared address for %s and %s", peer.host, other.host)
				}
			}
			listing := string(local(t, ctx, "pslist"))
			for _, line := range strings.Split(listing, "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 && fields[1] == "tunnel" && strings.Contains(line, peer.address) {
					peer.taskID = fields[0]
					break
				}
			}
			if peer.taskID == "" {
				t.Fatalf("task list omitted tunnel ID for %s:\n%s", peer.host, listing)
			}
			active[peer.host] = true
		}
		assertBanner := func(peer struct{ host, address, port, taskID string }) {
			t.Helper()
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort(peer.address, peer.port), 5*time.Second)
			if err != nil {
				t.Fatalf("connect through %s: %v", peer.host, err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			banner, err := bufio.NewReader(conn).ReadString('\n')
			_ = conn.Close()
			if err != nil || !strings.HasPrefix(banner, "SSH-") {
				t.Fatalf("%s returned %q: %v", peer.host, banner, err)
			}
		}
		for _, peer := range peers {
			assertBanner(peer)
		}
		udp := run(t, ctx, "tunnel", peers[1].host+":udp", "--name", "shared-udp")
		if got := tunnelAddress(t, udp); got != peers[1].address {
			t.Fatalf("UDP address %s differs from TCP %s", got, peers[1].address)
		}
		local(t, ctx, "kill", "shared-udp")
		local(t, ctx, "kill", peers[0].taskID)
		active[peers[0].host] = false
		assertBanner(peers[1])
		assertBanner(peers[2])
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
		launch := exec.CommandContext(ctx, binary, "sh", host, "--name", name, "--live-on", "--no-profile", "-F", configFile)
		var uid string
		runOpenSSHTerminal(t, ctx, launch, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("state=original; printf 'READY_%s=%s\\n' id \"$SSHO_ID\"\n")
			_, uid, _ = strings.Cut(strings.TrimSpace(ansi.Strip(wait("READY_id="))), "READY_id=")
			if len(uid) != 8 {
				t.Fatalf("expected task ID, got %q", uid)
			}
			// The live shell survives an SSH connection loss and keeps its state.
			send("echo reconnect-ready\n")
			wait("reconnect-ready")
			(<-connections).Close()
			wait("Reconnecting")
			send("state=replayed\n")
			wait("Connected " + host + ":" + name)
			send("printf 'STATE_%s\\n' \"$state\"\n")
			wait("STATE_original")
			<-connections
			send("\x02d")
			wait("Detached from " + host + ":" + name)
		})
		attach := exec.CommandContext(ctx, binary, "attach", uid, "-F", configFile)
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
		cmd := exec.CommandContext(ctx, binary, "sh", host, "--name", name, "--live-on", "--no-profile", "-F", proxyConfig(t, proxy))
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
			replacementID = findResource(t, []byte(remoteCLI(t, ctx, "pslist")), "shell/"+name).ShortID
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

	scenario("copy-id preserves existing lines and appends the configured key once", func(t *testing.T, ctx context.Context) {
		// Authentication uses the fixture's separate bootstrap key file.
		run(t, ctx, "sh", host, "--", "sh", "-c", "mkdir -p ~/.ssh && printf '# prior entry' > ~/.ssh/authorized_keys")
		for range 2 {
			run(t, ctx, "copy-id", host)
		}
		pub, err := os.ReadFile(filepath.Join(fixture, "identity.pub"))
		if err != nil {
			t.Fatal(err)
		}
		want := "# prior entry\n" + strings.Join(strings.Fields(string(pub))[:2], " ") + "\n"
		if got := run(t, ctx, "sh", host, "--", "sh", "-c", "cat ~/.ssh/authorized_keys"); got != want {
			t.Fatalf("unexpected authorized_keys: %q", got)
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
			if !strings.Contains(string(out), "Ended shell "+name) {
				t.Fatalf("missing result for %s:\n%s", name, out)
			}
		}
		if out := local(t, ctx, "kill", names[2]); !strings.Contains(string(out), "Ended shell "+names[2]) {
			t.Fatalf("missing result for single task:\n%s", out)
		}
	})

	// The remote daemon knows the direct launcher's ID, even though it
	// cannot read the launching account's local task registry.

	scenario("remote program exit and cached inventory", func(t *testing.T, ctx context.Context) {
		const name = "program-inventory"
		const argument = "private fixture argument"
		// The host title can show an address only when the alias names a single
		// endpoint. Other scenarios deliberately route fixture-alias through a proxy.
		const inventoryHost = "inventory-host"
		cleanRemote(t, inventoryHost+":"+name)
		cmd := command(ctx, "sh", "-t", inventoryHost, "--name", name, "--", "/bin/sh", "-c",
			"read -r start; printf 'ARG=%s\\n' \"$1\"; read -r reply; exit 23", "fixture", argument)
		out, err := runTerminal(t, ctx, cmd, func(send func(string), wait terminalWait) {
			wait("Connected ")
			send("\n")
			wait("ARG=" + argument)
			if home := os.Getenv("SSHO_HOME"); home != "" {
				path := filepath.Join(home, "state", "connections", "participation.db")
				// Observations record remote inventory, while the program's
				// output and arguments stay on the terminal stream.
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), name) || strings.Contains(string(data), argument) {
					t.Fatal("unexpected program details in participation state")
				}
			}
			remoteList := remoteCLI(t, ctx, "pslist")
			if !strings.HasPrefix(remoteList, "HOST (") || !strings.Contains(remoteList, argument) {
				t.Fatalf("unexpected managing account inventory:\n%s", remoteList)
			}
			localList := string(local(t, ctx, "pslist"))
			if !strings.Contains(localList, "HOST  "+inventoryHost+"  sshore-fixture@127.0.0.1:2222 (") ||
				!strings.Contains(localList, name) || !strings.Contains(localList, "seen ") ||
				strings.Contains(localList, "on "+inventoryHost) || strings.Contains(localList, argument) {
				t.Fatalf("unexpected cached program details:\n%s", localList)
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
		attach("export SSHO_FIXTURE=retained\n\x02d", "Detached from")
		for attempt := range 2 {
			cancelShutdown := exec.CommandContext(ctx, binary, "kill", "--all", host, "-v", "-F", config)
			cancelShutdown.Stdin = strings.NewReader("n\n")
			out, err := cancelShutdown.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "End 1 active ssho tasks on "+host) ||
				!strings.Contains(string(out), "cancelled; no tasks ended") {
				t.Fatalf("declined shutdown: %s (%v)", out, err)
			}
			// Each CLI invocation owns one SSH connection for the entire operation.
			if count := strings.Count(string(out), "Authenticated using"); count != 1 {
				t.Fatalf("shutdown attempt %d authenticated %d times, want 1: %s", attempt+1, count, out)
			}
		}
		attach("printf 'VALUE=%s:%s\\n' \"$(id -un)\" \"$SSHO_FIXTURE\"\nexit\n",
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
			send("printf 'ROUTE_%s=%.8s\\n' id \"$SSHO_ID\"\n")
			_, uid, _ := strings.Cut(strings.TrimSpace(ansi.Strip(wait("ROUTE_id="))), "ROUTE_id=")
			if len(uid) != 8 {
				t.Fatalf("invalid task ID %q", uid)
			}
			runOpenSSHTerminal(t, ctx, exec.CommandContext(ctx, binary, "sh", host, "--name", "new-default", "--no-profile", "-F", second), func(send func(string), wait terminalWait) {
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
		const report = "printf 'RESUME_%s=%.8s\\n' ID \"$SSHO_ID\"\n"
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
		if findResource(t, local(t, ctx, "pslist"), "shell/resume-root").Identity == "" {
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
			send("mkdir child-dir; export CHILD_MARK=from-parent; ssho sh :./child-dir --name local-child --no-profile; launch_status=$?\n")
			wait("Connected :local-child")
			send("printf 'CHILD_%s=%s:%s\\n' context \"$CHILD_MARK\" \"${PWD##*/}\"\n")
			wait("CHILD_context=from-parent:child-dir")
			// A live ancestor cannot become this child's target. The invoking
			// command receives failure once this terminal is back in the child.
			send("ssho attach local-parent; printf 'SWITCH_%s=%s\\n' status \"$?\"\n")
			wait("SWITCH_status=1")
			send("exit\n")
			wait("Connected :local-parent")
			send("printf 'LAUNCH_%s=%s\\n' status \"$launch_status\"\n")
			wait("LAUNCH_status=0")
			// A program that exits immediately still completed its terminal handoff.
			send("ssho sh -t --name quick-child -- printf 'ARG_%s=[%s]\\n' value 'two words'; quick_status=$?\n")
			wait("ARG_value=[two words]")
			wait("Connected :local-parent")
			send("printf 'QUICK_%s=%s\\n' status \"$quick_status\"\n")
			wait("QUICK_status=0")
			send("exit\n")
			wait("ssho>", true)
			send("exit\n")
		})
	})
	scenario("retained child sessions resume under their parent without losing state", func(t *testing.T, ctx context.Context) {
		root := host + ":scoped-root"
		cleanRemote(t, root)
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", strings.TrimPrefix(root, host+":"), "--no-profile", "--no-login"), func(send func(string), wait terminalWait) {
			wait("Connected " + root)
			// Separate fixture accounts have distinct identities and share the system hostname.
			send("ssho sh --name scoped-child --no-profile\n")
			wait("Connected " + host + ":scoped-child")
			// A grandchild on this daemon uses the original client's SSH connection.
			send("ssho sh --name scoped-grandchild --no-profile\n")
			wait("Connected " + host + ":scoped-grandchild")
			// An ancestor already owns this tree. Failed entry must return input to the grandchild.
			send("ssho attach scoped-root; printf 'HANDOFF_%s=%s\\n' status \"$?\"\n")
			wait("HANDOFF_status=1")
			send("exit\n")
			wait("Connected " + host + ":scoped-child")
			send("printf 'CHILD_%s=%s\\n' id \"$SSHO_ID\"\n")
			_, uid, _ := strings.Cut(strings.TrimSpace(ansi.Strip(wait("CHILD_id="))), "CHILD_id=")
			if len(uid) != 8 {
				t.Fatalf("expected child task ID, got %q", uid)
			}
			send("export SSHO_SCOPE_TEST=retained; printf 'SCOPE_%s=%s\\n' state \"$SSHO_SCOPE_TEST\"\n")
			wait("SCOPE_state=retained")
			send("ssho d 3m\n")
			wait("Connected " + root)
			// Knowing the full task ID on the same account does not grant
			// the parent's reserved terminal.
			out, err := runTerminal(t, ctx, command(ctx, "attach", uid), func(func(string), terminalWait) {})
			if err == nil || !strings.Contains(string(out), "from its parent") {
				t.Fatalf("independent client could enter the child: %v\n%s", err, out)
			}
			send("ssho a scoped-child\n")
			wait("Connected " + host + ":scoped-child")
			send("printf 'SCOPE_%s=%s\\n' resumed \"$SSHO_SCOPE_TEST\"\n")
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
		const report = "printf 'BUILD_%s=%s:%s:%.8s\\n' state \"$$\" \"$SSHO_BUILD\" \"$SSHO_ID\"\n"
		var recorded string
		runOpenSSHTerminal(t, ctx, parent, func(send func(string), wait terminalWait) {
			wait("Connected :dev")
			send("ssho shell " + host + " --name build --no-profile --no-login -F " + quote(config) + "\n")
			wait("Connected " + child)
			send("export SSHO_BUILD=retained; " + report)
			const marker = "BUILD_state="
			line := ansi.Strip(wait(marker))
			_, state, _ := strings.Cut(strings.TrimSpace(line), marker)
			pid, remainder, _ := strings.Cut(state, ":")
			value, childID, _ := strings.Cut(remainder, ":")
			if number, err := strconv.Atoi(pid); err != nil || number <= 0 || value != "retained" || len(childID) != 8 {
				t.Fatalf("unexpected remote shell state: %q", line)
			}
			recorded = marker + state
			tree := string(local(t, ctx, "pstree"))
			// An independent SSH session is grouped by host, even while its local launcher is alive.
			rootHost, listed := "", false
			for _, row := range strings.Split(tree, "\n") {
				if strings.HasPrefix(row, "├── ") || strings.HasPrefix(row, "╰── ") {
					_, rootHost, _ = strings.Cut(row, "── ")
				} else if rootHost == host {
					indent, label, ok := strings.Cut(row, "── ")
					if ok && (indent == "    ├" || indent == "    ╰" || indent == "│   ├" || indent == "│   ╰") &&
						strings.HasPrefix(label, "shell/"+childID+" ") {
						listed = true
					}
				}
			}
			if !listed {
				t.Fatalf("remote shell should be listed directly under its host:\n%s", tree)
			}
			// The calling shell keeps its foreground attachment while its client runs.
			send("ssho detach\n")
			wait("Detached from " + child)
			send("ssho attach " + childID + "\n")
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
		outer := host + ":hosted-outer"
		inner := "127.0.0.1:hosted-inner"
		runOpenSSHTerminal(t, ctx, command(ctx, "sh", host, "--name", "hosted-outer", "--no-profile"), func(send func(string), wait terminalWait) {
			wait("Connected " + outer)
			// The key path uses the initiating account’s home. The fixture SSH
			// server acts as the destination for both independent logins.
			send("export OUTER_MARK=original; ssho sh 127.0.0.1 --name hosted-inner --no-profile -p 2222 -i ~/nested-key -o UserKnownHostsFile=" + filepath.Join(fixture, "known_hosts") + "\n")
			wait("Connected " + inner)
			if _, err := os.Stat(filepath.Join(os.Getenv("SSHO_HOME"), "daemon", "daemon.json")); !os.IsNotExist(err) {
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
			send("ssho sh " + host + " --name nested-build --no-profile --no-login -F " + quote(config) + "\n")
			wait("Connected " + build)
			send("ssho sh --name saved-child --no-profile --no-login\n")
			wait("Connected " + child)
			send("export SSHO_PANEL_CHECK=kept; ssho detach\n")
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
			send("printf 'SAVED_%s=%s\n' state \"$SSHO_PANEL_CHECK\"\nexit\n")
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
			send("printf 'STREAM_%s=%s\\n' id \"$SSHO_ID\"\n")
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
		data, err := os.ReadFile(filepath.Join(os.Getenv("SSHO_HOME"), "daemon", "daemon.json"))
		if err != nil {
			t.Fatal(err)
		}
		var daemon struct {
			UID, DataAddress, Token string
			ProtocolVersion         uint32
		}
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
			raw, err := (&net.Dialer{}).DialContext(ctx, "tcp4", daemon.DataAddress)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = raw.Close() })
			stream := raw
			if err := stream.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			request["protocol_version"] = daemon.ProtocolVersion
			input, err := json.Marshal(struct {
				Token           string
				ProtocolVersion uint32
				Kind            string
				Input           string
			}{daemon.Token, daemon.ProtocolVersion, "task", uid})
			if err != nil {
				t.Fatal(err)
			}
			if err := sshio.WriteControlFrame(stream, input, 1<<20); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(stream)
			body, err := sshio.ReadControlFrame(reader, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			var problem string
			if err := json.Unmarshal(body, &problem); err != nil || problem != "" {
				t.Fatalf("task stream rejected: %s (%v)", problem, err)
			}
			line, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			if err := sshio.WriteControlFrame(stream, line, 1<<20); err != nil {
				t.Fatal(err)
			}
			line, err = sshio.ReadControlFrame(reader, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			var reply terminalReply
			if err := json.Unmarshal(line, &reply); err != nil {
				t.Fatal(err)
			}
			_ = stream.SetDeadline(time.Time{})
			return stream, reader, reply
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
			send("printf 'LOCAL_%s=%s\\n' session \"$SSHO_ID\"\r")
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
		root := filepath.Join(os.Getenv("SSHO_HOME"), "state")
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
		out, err := exec.CommandContext(ctx, binary, "pslist").CombinedOutput()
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
			wait("End 1 active ssho tasks on local and stop the daemon? [y/N]", true)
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
			shell.Env = append(shell.Environ(), "SSHO_SIGNAL_TEST_PIDFILE="+pidFile)
			runOpenSSHTerminal(t, ctx, shell, func(send func(string), wait terminalWait) {
				wait("Connected :signal-test")
				send("printf '%s' \"$$\" > \"$SSHO_SIGNAL_TEST_PIDFILE\"; printf 'shell-%s\\n' ready\r")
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
		if out := local(t, ctx, "pslist"); strings.Contains(string(out), name) {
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
		root := filepath.Join(os.Getenv("SSHO_HOME"), "state")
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
		if out, err := decline.CombinedOutput(); err == nil ||
			!strings.Contains(string(out), "0 active ssho tasks and clear state and caches for") ||
			!strings.Contains(string(out), "[y/N]") {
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
		if _, err := os.Stat(userFile); !os.IsNotExist(err) {
			t.Fatalf("reset left data inside the cleared state directory: %v", err)
		}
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
