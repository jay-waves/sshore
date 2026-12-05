//go:build integration

package tests_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func TestWindowsOpenSSH(t *testing.T) {
	const host = "127.0.0.1"
	const endpoint = host + ":ci-shell"
	key, hosts := os.Getenv("SSHORE_TEST_WINDOWS_SSH_KEY"), os.Getenv("SSHORE_TEST_WINDOWS_SSH_HOSTS")
	if key == "" || hosts == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("Windows OpenSSH fixture was not configured")
		}
		t.Skip("requires the Windows OpenSSH fixture")
	}
	sshOptions := []string{"-F", "none", "-p", "22222", "-l", "sshore-fixture", "-i", key,
		"-o", "IdentitiesOnly=yes", "-o", "UserKnownHostsFile=" + hosts, "-o", "StrictHostKeyChecking=yes"}
	t.Run("ping measures the authenticated SSH connection", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		args := append([]string{"ping", host, "--count", "3", "--ssh"}, sshOptions...)
		output, err := exec.CommandContext(ctx, os.Getenv("SSHORE_TEST_WINDOWS_CLIENT"), args...).CombinedOutput()
		if err != nil || !strings.Contains(string(output), "(3 samples)") {
			t.Fatalf("ping: %s (%v)", output, err)
		}
	})
	fixtureSSH := func(ctx context.Context, remote string) *exec.Cmd {
		args := append([]string{"-o", "BatchMode=yes"}, sshOptions...)
		return exec.CommandContext(ctx, "ssh.exe", append(args, host, remote)...)
	}
	t.Run("copy-id installs one account key and preserves it on retry", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		binary := os.Getenv("SSHORE_TEST_WINDOWS_CLIENT")
		copyKey := func(extra ...string) ([]byte, error) {
			args := append([]string{"copy-id", host}, extra...)
			args = append(append(args, "--ssh"), sshOptions...)
			return exec.CommandContext(ctx, binary, args...).CombinedOutput()
		}
		// The fixture authenticates with a separate bootstrap file; installing
		// the key must not depend on the managed remote service being deployed.
		if b, e := copyKey("--windows-admins"); e == nil {
			t.Fatalf("standard account accepted shared administrator store: %s", b)
		}
		if b, e := copyKey(); e != nil {
			t.Fatalf("install: %v: %s", e, b)
		}
		// Keep the first installed key past a snapshot block and start with an
		// unterminated final line. A second installation must find the key.
		seed := fixtureSSH(ctx, `powershell.exe -NoProfile -Command "$prefix=('#'+('x'*100)+[char]10)*1000; [IO.File]::WriteAllText((Join-Path $env:USERPROFILE '.ssh/authorized_keys'),$prefix+'# prior entry',[Text.Encoding]::ASCII)"`)
		if b, e := seed.CombinedOutput(); e != nil {
			t.Fatalf("seed existing file: %v: %s", e, b)
		}
		for range 2 {
			if b, e := copyKey(); e != nil {
				t.Fatalf("append or retry: %v: %s", e, b)
			}
		}
		got, e := fixtureSSH(ctx, `type .ssh\authorized_keys`).Output()
		if e != nil {
			t.Fatal(e)
		}
		pub, e := os.ReadFile(key + ".pub")
		if e != nil {
			t.Fatal(e)
		}
		fields := strings.Fields(string(pub))
		want := strings.Repeat("#"+strings.Repeat("x", 100)+"\n", 1000) + "# prior entry\n" + strings.Join(fields[:2], " ") + "\n"
		if strings.ReplaceAll(string(got), "\r\n", "\n") != want {
			t.Fatalf("authorized_keys changed on append or retry (%d bytes)", len(got))
		}
	})
	t.Run("shared administrator store has a protected ACL", func(t *testing.T) {
		// Exercise the real Windows ACL APIs under the fixture administrator,
		// using an isolated ProgramData tree rather than the host's sshd files.
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "ssh"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SSHORE_TEST_DATA_ROOT", root)
		script, err := filepath.Abs(filepath.Join("..", "..", "internal", "ssh", "copy_id.ps1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("SSHORE_TEST_INSTALL_SCRIPT", script)
		pub, err := os.ReadFile(key + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$env:ProgramData=$env:SSHORE_TEST_DATA_ROOT; $shared=$true; $expected='e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'; $key=[Console]::ReadLine(); & ([ScriptBlock]::Create([IO.File]::ReadAllText($env:SSHORE_TEST_INSTALL_SCRIPT)))`)
		cmd.Stdin = strings.NewReader(strings.TrimSpace(string(pub)) + "\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install into isolated shared store: %v: %s", err, out)
		}
		file := filepath.Join(root, "ssh", "administrators_authorized_keys")
		got, err := os.ReadFile(file)
		if err != nil || strings.TrimSpace(string(got)) != strings.TrimSpace(string(pub)) {
			t.Fatalf("shared store: %q, %v", got, err)
		}
		t.Setenv("SSHORE_TEST_KEY_FILE", file)
		cmd = exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$ErrorActionPreference='Stop'; $a=[IO.File]::GetAccessControl($env:SSHORE_TEST_KEY_FILE); if (!$a.AreAccessRulesProtected) {throw $a.Sddl}; $a.GetAccessRules($true,$true,[Security.Principal.SecurityIdentifier]) | ForEach-Object {$_.IdentityReference.Value} | Sort-Object`)
		acl, err := cmd.CombinedOutput()
		if err != nil || strings.Join(strings.Fields(string(acl)), ",") != "S-1-5-18,S-1-5-32-544" {
			t.Fatalf("shared store ACL: %q, %v", acl, err)
		}
		t.Run("copy-id tolerates a reader and waits for a writer to finish", func(t *testing.T) {
			reader, err := os.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			writer, err := os.OpenFile(file, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()

			cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$env:ProgramData=$env:SSHORE_TEST_DATA_ROOT; $shared=$true; [Console]::WriteLine('ready'); & ([ScriptBlock]::Create([IO.File]::ReadAllText($env:SSHORE_TEST_INSTALL_SCRIPT)))`)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Process.Kill()
			output := bufio.NewReader(stdout)
			ready, err := output.ReadString('\n')
			if err != nil || strings.TrimSpace(ready) != "ready" {
				t.Fatalf("start snapshot: %q, %v", ready, err)
			}
			// Keep the writer open through the first attempt. The reader stays
			// open for the entire operation, including the successful retry.
			time.Sleep(time.Second)
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			snapshot, err := io.ReadAll(output)
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(snapshot)) != base64.StdEncoding.EncodeToString(got) {
				t.Fatalf("unexpected snapshot: %q", snapshot)
			}
		})

	})
	raw := func(t *testing.T, ctx context.Context, operation, release, mode, name string) (reply struct {
		Type            string `json:"type"`
		Error           string `json:"error"`
		SoftwareVersion string `json:"software_version"`
	}) {
		t.Helper()
		request, err := json.Marshal(map[string]any{
			"release": release, "operation": operation, "mode": mode, "name": name,
		})
		if err != nil {
			t.Fatal(err)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		id, err := os.ReadFile(filepath.Join(home, ".sshore", "deployment-id"))
		if err != nil {
			t.Fatal(err)
		}
		var diagnostic strings.Builder
		probe := fixtureSSH(ctx, `.\.sshore\clients\`+string(id)+`\0.0.0\sshore.exe service`)
		probe.Stdin = strings.NewReader(string(request) + "\n")
		probe.Stderr = &diagnostic
		out, runErr := probe.Output()
		if len(out) == 0 || out[0] != 1 {
			t.Fatalf("remote %s did not acknowledge startup: %v\n%s\n%s", operation, runErr, out, diagnostic.String())
		}
		frames := bufio.NewReader(bytes.NewReader(out[1:]))
		greeting, err := sshio.ReadControlFrame(frames, 4096)
		if err != nil {
			t.Fatalf("read remote greeting: %v", err)
		}
		var hello struct {
			Release string `json:"release"`
		}
		if err := json.Unmarshal(greeting, &hello); err != nil || hello.Release != "0.0.0" {
			t.Fatalf("unexpected remote greeting: %q (%v)", greeting, err)
		}
		body, err := sshio.ReadControlFrame(frames, 4096)
		if err != nil {
			t.Fatalf("read remote %s response: %v", operation, err)
		}
		if err := json.Unmarshal(body, &reply); err != nil {
			t.Fatalf("remote %s response: %v (%v)\n%s\n%s", operation, err, runErr, out, diagnostic.String())
		}
		if runErr == nil || reply.Type != "fatal" {
			t.Fatalf("expected service rejection, got %s (exit %v)", out, runErr)
		}
		return reply
	}
	// Each scenario owns its deadline and account daemon. An idle daemon from
	// an earlier scenario may have exited, and a ConPTY frontend cannot
	// start a replacement outside its enclosing test job.
	type terminalRun func(verb, target string, args []string, steps func(func(string), terminalWait))
	client := func(t *testing.T) (context.Context, func(...string) *exec.Cmd, terminalRun) {
		t.Helper()
		ctx, command := windowsClient(t)
		run := func(verb, target string, args []string, steps func(func(string), terminalWait)) {
			t.Helper()
			if verb == "shell" {
				hostName, name, _ := strings.Cut(target, ":")
				target = hostName
				if name != "" {
					args = append(args, "--name", name)
				}
			}
			args = append(append([]string{verb, target}, args...), "--ssh")
			args = append(args, sshOptions...)
			if out, err := runWindowsTerminal(t, ctx, command(args...), steps); err != nil {
				t.Fatalf("Windows OpenSSH client: %v\n%s", err, out)
			}
		}
		return ctx, command, run
	}
	if !t.Run("cold start detach and reattach", func(t *testing.T) {
		ctx, _, run := client(t)
		run("shell", endpoint, []string{"--no-profile"}, func(send func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			send("echo CI_ACCOUNT=%USERNAME%\r")
			wait("CI_ACCOUNT=sshore-fixture")
			send("set SSHORE_REMOTE_STATE=retained\r")
			send("echo CI_READY=%SSHORE_REMOTE_STATE%\r")
			wait("CI_READY=retained")
			send("\x02d")
			wait("Detached from " + endpoint)
		})
		run("attach", host, nil, func(send func(string), wait terminalWait) {
			wait("CI_READY=retained")
			send("echo CI_RESUMED=%SSHORE_REMOTE_STATE%\r")
			wait("CI_RESUMED=retained")
			send("exit\r")
		})
		if reply := raw(t, ctx, "shell", "0.0.0", "attach", "ci-shell"); !strings.Contains(reply.Error, "does not exist") {
			t.Fatalf("exited shell remained attachable: %q", reply.Error)
		}
	}) {
		return
	}
	t.Run("copy reads back the original bytes after a refused overwrite", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		dir := t.TempDir()
		copyFile := func(args ...string) *exec.Cmd {
			args = append(append([]string{"cp"}, args...), "--ssh")
			cmd := exec.CommandContext(ctx, os.Getenv("SSHORE_TEST_WINDOWS_CLIENT"), append(args, sshOptions...)...)
			cmd.Dir = dir
			return cmd
		}
		name := "copy-" + rand.Text() + ".bin"
		target := host + ":~/" + name
		payload := strings.Repeat("Windows\x00\xff\r\n", 4096)
		source := filepath.Join(dir, "source")
		if err := os.WriteFile(source, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		windowsRun(t, copyFile("source", target))
		defer func() { windowsRun(t, fixtureSSH(ctx, "del "+name)) }()
		if err := os.WriteFile(source, []byte("replacement"), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := copyFile("source", target).CombinedOutput(); err == nil || !strings.Contains(string(out), "destination already exists") {
			t.Fatalf("overwrite: %v\n%s", err, out)
		}
		windowsRun(t, copyFile(host+":C:/Users/sshore-fixture/"+name, "download"))
		requireFile(t, filepath.Join(dir, "download"), payload)
	})
	t.Run("copies files and directories within the SSH host", func(t *testing.T) {
		ctx, command := windowsClient(t)
		project := "native-copy-" + rand.Text()
		windowsRun(t, fixtureSSH(ctx, `mkdir `+project+`\tree\empty`))
		windowsRun(t, fixtureSSH(ctx, `mkdir `+project+`\out`))
		defer func() { windowsRun(t, fixtureSSH(ctx, `rmdir /s /q `+project)) }()

		copyFile := func(args ...string) {
			t.Helper()
			args = append(append([]string{"cp"}, args...), "--ssh")
			windowsRun(t, command(append(args, sshOptions...)...))
		}
		file := filepath.Join(t.TempDir(), "source")
		if err := os.WriteFile(file, []byte("on the Windows SSH host"), 0600); err != nil {
			t.Fatal(err)
		}
		root := host + ":~/" + project + "/"
		copyFile(file, root+"tree/report [1].txt")
		copyFile(root+"tree/report [1].txt", root+"out/renamed.txt")
		copyFile("-r", root+"tree/", root+"out/")
		for _, name := range []string{"renamed.txt", "report [1].txt"} {
			got, err := command(append([]string{"cp", root + "out/" + name, "-", "--ssh"}, sshOptions...)...).Output()
			if err != nil || string(got) != "on the Windows SSH host" {
				t.Fatalf("copied content for %s = %q (%v)", name, got, err)
			}
		}
		windowsRun(t, fixtureSSH(ctx, `if not exist `+project+`\out\empty\NUL exit /b 1`))
	})
	t.Run("program service relays redirected standard input", func(t *testing.T) {
		_, command := windowsClient(t)
		args := append([]string{"go", host, "--ssh"}, sshOptions...)
		args = append(args, "--", "findstr.exe", "/X", "/C:pipe marker")
		cmd := command(args...)
		cmd.Stdin = strings.NewReader("skip\r\npipe marker\r\n")
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != "pipe marker" {
			t.Fatalf("remote redirected program: %v, stdout %q", err, out)
		}
	})
	t.Run("mounted drive starts a program in the remote Windows directory", func(t *testing.T) {
		_, command := windowsClient(t)
		args := append([]string{"mount", host + ":~", ":", "--read-only", "--ssh"}, sshOptions...)
		out := string(windowsRun(t, command(args...)))
		_, details, _ := strings.Cut(out, "Started mount/")
		name, details, found := strings.Cut(details, ":")
		if !found || name == "" {
			t.Fatalf("missing mount task: %s", out)
		}
		defer windowsRun(t, command("kill", name))
		_, point, _ := strings.Cut(details, " -> ")
		drive, _, _ := strings.Cut(point, " · ")
		if len(drive) != 2 || drive[1] != ':' {
			t.Fatalf("missing mounted drive: %s", out)
		}
		// The initial mount deployed SSHore in the remote fixture account's .sshore directory.
		got := windowsRun(t, command("go", drive+`\.sshore:`, "--", "cmd.exe", "/d", "/c", "cd"))
		want := `C:\Users\sshore-fixture\.sshore`
		if !strings.EqualFold(strings.TrimSpace(string(got)), want) {
			t.Fatalf("remote working directory = %q, want %q", got, want)
		}
	})
	t.Run("deployed service rejects a release mismatch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		for _, operation := range []string{"shell", "cp-agent", "mount-agent", "forward-agent"} {
			reply := raw(t, ctx, operation, "0.0.1", "new", "wrong-release")
			if reply.SoftwareVersion != "0.0.0" || !strings.Contains(reply.Error, "0.0.1") {
				t.Fatalf("wrong release diagnostic: %+v", reply)
			}
		}
	})
	t.Run("origin resource approval", func(t *testing.T) {
		_, command, run := client(t)
		testWindowsOriginApproval(t, host, command, func(t *testing.T, endpoint string, steps func(func(string), terminalWait)) {
			run("shell", endpoint, []string{"--no-profile"}, steps)
		})
	})
	t.Run("kill a detached shell", func(t *testing.T) {
		ctx, command, run := client(t)
		const target = host + ":ci-kill"
		run("shell", target, []string{"--no-profile"}, func(send func(string), wait terminalWait) {
			wait("Connected " + target)
			send("\x02d")
			wait("Detached from " + target)
		})
		windowsRun(t, command(append([]string{"kill", "ci-kill", "--ssh"}, sshOptions...)...))
		if reply := raw(t, ctx, "shell", "0.0.0", "attach", "ci-kill"); !strings.Contains(reply.Error, "does not exist") {
			t.Fatalf("expected killed task to be absent, got %q", reply.Error)
		}
	})
	for _, reverse := range []bool{false, true} {
		name := "direct forward"
		if reverse {
			name = "reverse forward"
		}
		t.Run(name, func(t *testing.T) {
			_, command := windowsClient(t)
			testWindowsForward(t, command, host, sshOptions, reverse)
		})
	}
	t.Run("remote reset removes the matching server and its state", func(t *testing.T) {
		ctx, command, run := client(t)
		const name = "ci-reset"
		run("shell", host+":"+name, []string{"--no-profile"}, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":" + name)
			send("\x02d")
			wait("Detached from " + host + ":" + name)
		})
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		id, err := os.ReadFile(filepath.Join(home, ".sshore", "deployment-id"))
		if err != nil {
			t.Fatal(err)
		}
		dir := `.\.sshore\clients\` + string(id) + `\0.0.0`
		// Inspect the remote filesystem without deploying the server again.
		rawCommand := func(remote string) {
			windowsRun(t, fixtureSSH(ctx, remote))
		}
		state := dir + `\state\daemon\daemon.json`
		log := `.\.sshore\logs\daemon-` + string(id) + `-0.0.0.log`
		rawCommand(`if not exist ` + state + ` exit /b 1`)
		rawCommand(`if not exist ` + log + ` exit /b 1`)
		reset := command(append([]string{"kill", host, "--all", "--reset", "--ssh"}, sshOptions...)...)
		reset.Stdin = strings.NewReader("y\n")
		if out := windowsRun(t, reset); strings.Contains(string(out), name) ||
			!strings.Contains(string(out), host) || !strings.Contains(string(out), "0.0.0") {
			t.Fatalf("reset did not display the host and release:\n%s", out)
		}
		rawCommand(`if exist ` + dir + `\sshore.exe exit /b 1`)
		rawCommand(`if exist ` + state + ` exit /b 1`)
		// The account log is outside the deployment and preserves reset history.
		rawCommand(`if not exist ` + log + ` exit /b 1`)
		run("shell", host+":ci-after-reset", []string{"--no-profile"}, func(send func(string), wait terminalWait) {
			wait("Connected " + host + ":ci-after-reset")
			send("exit\r")
		})
	})
}

func testWindowsForward(t *testing.T, command func(...string) *exec.Cmd, host string, sshOptions []string, reverse bool) {
	t.Helper()
	listen := func() net.Listener {
		t.Helper()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return listener
	}
	service := listen()
	defer service.Close()
	reserved := listen()
	address := reserved.Addr().String()
	servicePort := service.Addr().(*net.TCPAddr).Port
	forwardPort := reserved.Addr().(*net.TCPAddr).Port
	source, target := fmt.Sprintf("%s:%d", host, servicePort), fmt.Sprintf(":%d", forwardPort)
	if reverse {
		source, target = fmt.Sprintf(":%d", servicePort), fmt.Sprintf("%s:%d", host, forwardPort)
	}
	args := append([]string{"forward", source, target, "--ssh"}, sshOptions...)
	if !reverse {
		// A failed worker startup must release its registration. The same
		// endpoint can be started immediately after its blocker is removed.
		if out, err := command(args...).CombinedOutput(); err == nil || strings.Contains(string(out), "Started forward/") {
			reserved.Close()
			t.Fatalf("forward worker accepted an occupied port: %v\n%s", err, out)
		}
	}
	_ = reserved.Close()
	out := windowsRun(t, command(args...))
	_, task, found := strings.Cut(string(out), "Started forward/")
	task, _, _ = strings.Cut(task, ":")
	if !found || task == "" {
		t.Fatalf("missing forward task in %q", out)
	}
	id := task
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			windowsRun(t, command("kill", id))
		}
	})

	// Two clients share the SSH connection. Each backend waits for EOF
	// before replying, so the relay must preserve TCP half-close.
	tcpService := service.(*net.TCPListener)
	_ = tcpService.SetDeadline(time.Now().Add(5 * time.Second))
	var clients, backends [2]*net.TCPConn
	for i := range clients {
		client, err := net.DialTimeout("tcp4", address, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		backend, err := tcpService.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		defer backend.Close()
		clients[i], backends[i] = client.(*net.TCPConn), backend
	}
	for i, client := range clients {
		backend := backends[i]
		_ = client.SetDeadline(time.Now().Add(5 * time.Second))
		_ = backend.SetDeadline(time.Now().Add(5 * time.Second))
		msg := fmt.Sprintf("stream %d", i)
		if _, err := io.WriteString(client, msg); err != nil {
			t.Fatal(err)
		}
		if err := client.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(backend); err != nil || string(got) != msg {
			t.Fatalf("request %q (%v)", got, err)
		}
		if _, err := io.WriteString(backend, msg); err != nil {
			t.Fatal(err)
		}
		if err := backend.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(client); err != nil || string(got) != msg {
			t.Fatalf("response %q (%v)", got, err)
		}
	}
	windowsRun(t, command("kill", id))
	stopped = true
	if conn, err := net.DialTimeout("tcp4", address, time.Second); err == nil {
		conn.Close()
		t.Fatal("forward listener still open after stop")
	}
}
