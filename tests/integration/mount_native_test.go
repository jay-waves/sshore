//go:build integration && (linux || windows)

package tests_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"golang.org/x/crypto/ssh"
)

type nativeReadHandler struct {
	replaceRoot                                                   string
	cutWrite                                                      bool
	writes                                                        atomic.Int32
	home                                                          string
	verifyUpdates                                                 bool
	opens, closes                                                 atomic.Int32
	missing, document, pathUpdates, handleUpdates, rejectedWrites atomic.Int32
}

// Only the test carrier observes requests. The real C++ export owns all file
// operations and replies, including negotiation and asynchronous notifications.
func (h *nativeReadHandler) forward(dst io.Writer, src io.Reader, disconnect func() error) error {
	buf := make([]byte, 4+1<<20)
	rejected := false
	for {
		if _, err := io.ReadFull(src, buf[:4]); err != nil {
			return err
		}
		n := int(binary.BigEndian.Uint32(buf))
		if n < 5 || n > len(buf)-4 {
			return fmt.Errorf("invalid frame size %d", n)
		}
		frame := buf[:4+n]
		if _, err := io.ReadFull(src, frame[4:]); err != nil {
			return err
		}
		if h.replaceRoot != "" && frame[4] == byte(sshfx.PacketTypeInit) {
			frame = bytes.Replace(frame, []byte("~/first"), []byte(h.replaceRoot), 1)
		}
		if n >= 9 {
			length := int(binary.BigEndian.Uint32(frame[9:]))
			if length <= len(frame)-13 {
				name, body := string(frame[13:13+length]), frame[13+length:]
				switch sshfx.PacketType(frame[4]) {
				case sshfx.PacketTypeLStat:
					switch name {
					case "/disconnect":
						return disconnect()
					case "/missing":
						h.missing.Add(1)
					case "/document":
						h.document.Add(1)
					}
				case sshfx.PacketTypeExtended:
					if name == "open-stat@jay-waves.github.io" {
						h.opens.Add(1)
					}
				case sshfx.PacketTypeOpen:
					h.opens.Add(1)
					rejected = h.verifyUpdates && name == "/rejected"
				case sshfx.PacketTypeClose:
					h.closes.Add(1)
				case sshfx.PacketTypeWrite:
					if h.cutWrite && h.writes.Add(1) == 2 {
						return disconnect()
					}
					if rejected && h.rejectedWrites.Add(1) == 2 {
						// Preserve the request ID and force a permission error without writing.
						frame = frame[:15]
						binary.BigEndian.PutUint32(frame, 11)
						frame[4] = byte(sshfx.PacketTypeLStat)
						binary.BigEndian.PutUint32(frame[9:], 2)
						copy(frame[13:], "..")
					}
				case sshfx.PacketTypeSetStat:
					if h.verifyUpdates && name == "/result" {
						h.pathUpdates.Add(1)
						if len(body) < 4 || binary.BigEndian.Uint32(body)&9 != 9 {
							return fmt.Errorf("split path update")
						}
					}
				case sshfx.PacketTypeFSetStat:
					if h.verifyUpdates && len(body) >= 12 && binary.BigEndian.Uint64(body[4:]) == 4 {
						h.handleUpdates.Add(1)
						if binary.BigEndian.Uint32(body)&13 != 13 {
							return fmt.Errorf("split handle update")
						}
					}
				}
			}
		}
		if _, err := dst.Write(frame); err != nil {
			return err
		}
	}
}

func TestNativeMountPipeline(t *testing.T) {
	const pipelineBlock = 64 << 10
	root := t.TempDir()
	data := make([]byte, 10*pipelineBlock+23)
	for i := range data {
		data[i] = byte(i / pipelineBlock)
	}
	if err := os.WriteFile(filepath.Join(root, "document"), data, 0600); err != nil {
		t.Fatal(err)
	}
	_, handler := runNativeProbe(t, root, "read-probe", true)
	if handler.document.Load() != 0 || handler.missing.Load() != 1 {
		t.Fatalf("unexpected LSTAT requests after READDIR: document=%d, missing=%d",
			handler.document.Load(), handler.missing.Load())
	}
}

func TestNativeMountWritesByDefault(t *testing.T) {
	root := t.TempDir()
	_, handler := runNativeProbe(t, root, "write-probe", false)
	if n := handler.rejectedWrites.Load(); n != 4 {
		t.Fatalf("failed write issued %d requests, want four with no replay", n)
	}
	if handler.pathUpdates.Load() != 1 || handler.handleUpdates.Load() != 1 {
		t.Fatalf("combined updates: path %d, handle %d", handler.pathUpdates.Load(), handler.handleUpdates.Load())
	}
	data, err := os.ReadFile(filepath.Join(root, "result"))
	if err != nil || string(data) != "aXY" {
		t.Fatalf("remote result %q, err %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(root, "scratch")); !os.IsNotExist(err) {
		t.Fatalf("scratch directory still present: %v", err)
	}
}

func TestNativeMountRebuildsAfterDisconnect(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "after"), []byte("again"), 0600); err != nil {
		t.Fatal(err)
	}
	output, _ := runNativeProbe(t, root, "reconnect-probe", true)
	if strings.ReplaceAll(string(output), "\r\n", "\n") != "ready\n" {
		t.Fatalf("expected one ready across two sessions, got %q", output)
	}
}

func nativeMountCommand(t *testing.T, ctx context.Context, worker, remote, point string, readOnly bool, handler *nativeReadHandler) (*exec.Cmd, func() error) {
	t.Helper()
	server := os.Getenv("SSHO_FS_SERVER")
	if server == "" {
		server = filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker))
	}
	if _, err := os.Stat(server); err != nil {
		t.Fatal(err)
	}
	cmd, listener, config := nativeSSHCommand(t, ctx, worker)
	cmd.Args = append(cmd.Args, "--managed", "--remote-root", remote)
	done := make(chan error, 1)
	go func() {
		err := serveNativeProbe(ctx, server, listener, config, handler)
		if point == "reconnect-probe" {
			// Cut the first connection during lookup or append.
			err = serveNativeProbe(ctx, server, listener, config, handler)
		}
		done <- err
	}()
	if point != "" {
		cmd.Args = append(cmd.Args, "--mount-point", point)
	}
	if readOnly {
		cmd.Args = append(cmd.Args, "--read-only")
	}
	return cmd, func() error {
		listener.Close()
		err := <-done
		if err == io.EOF {
			return nil
		}
		return err
	}
}

func TestNativeMountCancellation(t *testing.T) {
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	handler := &nativeReadHandler{home: mountTestRemotePath(t.TempDir())}
	cmd, wait := nativeMountCommand(t, ctx, probe, "~", "cancel", false, handler)
	cmd.Stdin = strings.NewReader("test\ncancel\n")
	output, err := cmd.Output()
	if serverErr := wait(); err == nil || ctx.Err() != nil || serverErr != nil ||
		!bytes.HasPrefix(output, []byte("prepare ")) || bytes.Contains(output, []byte("ready")) {
		t.Fatalf("cancel: worker %v, server %v, output %q", err, serverErr, output)
	}
}

func runNativeProbe(t *testing.T, root, fixture string, readOnly bool) ([]byte, *nativeReadHandler) {
	t.Helper()
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE to the ssho-sftp-probe executable")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	handler := &nativeReadHandler{home: mountTestRemotePath(root), verifyUpdates: fixture == "write-probe", cutWrite: fixture == "reconnect-probe" && !readOnly}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd, wait := nativeMountCommand(t, ctx, probe, "~", fixture, readOnly, handler)
	cmd.Args = append(cmd.Args, "--stats")
	input, control, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer control.Close()
	// Leave the control pipe open, but never supply credentials a second time.
	if _, err := io.WriteString(control, "test\nmount\n"); err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = input
	var log bytes.Buffer
	cmd.Stderr = &log
	output, err := cmd.Output()
	serverErr := wait()
	if err != nil || serverErr != nil {
		t.Fatalf("probe: %v, server: %v, output: %s", err, serverErr, log.String())
	}
	platform := "unix"
	if runtime.GOOS == "windows" {
		platform = "windows"
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"prepare " + hostname + " 127.0.0.1 " + platform, handler.home, handler.home} {
		line, rest, ok := bytes.Cut(output, []byte{'\n'})
		if !ok || strings.TrimSuffix(string(line), "\r") != want {
			t.Fatalf("unexpected mount preparation %q, want %q", line, want)
		}
		output = rest
	}
	if fixture == "reconnect-probe" {
		return output, handler
	}
	var metrics map[string]any
	if err := json.Unmarshal(log.Bytes(), &metrics); err != nil {
		t.Fatal(err, log.String())
	}
	if peak, ok := metrics["peak"].(float64); readOnly && (!ok || peak < 2) {
		t.Fatalf("bulk reads did not overlap on the wire: %v", metrics)
	}
	if readOnly && (metrics["read_hits"] != float64(1) || metrics["stat_hits"] != float64(3) || metrics["list_hits"] != float64(1)) {
		t.Fatalf("unexpected worker cache counters: %v", metrics)
	}
	if !readOnly && metrics["write_bytes"] != float64(3*256*1024+3) {
		t.Fatalf("unexpected worker write counters: %v", metrics)
	}
	return output, handler
}

func serveNativeProbe(ctx context.Context, server string, listener net.Listener, config *ssh.ServerConfig, handler *nativeReadHandler) error {
	return serveNativeSSH(listener, config, "ssho-export", func(stream ssh.Channel, raw net.Conn) error {
		return serveNativeExport(ctx, server, handler, stream, raw)
	})
}

func serveNativeExport(ctx context.Context, server string, handler *nativeReadHandler, stream ssh.Channel, raw net.Conn) error {
	cmd := exec.CommandContext(ctx, server)
	home := handler.home
	variable := "HOME"
	if runtime.GOOS == "windows" {
		variable = "USERPROFILE"
		home = filepath.FromSlash(strings.TrimPrefix(home, "/"))
	}
	cmd.Env = append(os.Environ(), variable+"="+home)
	cmd.Stdout, cmd.Stderr = stream, os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		err := handler.forward(input, stream, raw.Close)
		input.Close()
		done <- err
	}()
	err = cmd.Wait()
	stream.Close()
	if forwardErr := <-done; forwardErr != nil && forwardErr != io.EOF {
		return forwardErr
	}
	return err
}

func mountTestRemotePath(local string) string {
	remote := filepath.ToSlash(local)
	if runtime.GOOS == "windows" {
		return "/" + remote
	}
	return remote
}

func TestMountWorkerShutdown(t *testing.T) {
	for _, stop := range []string{"disconnect", "owner EOF", "SIGTERM"} {
		if stop == "SIGTERM" && runtime.GOOS == "windows" {
			continue
		}
		t.Run(stop, func(t *testing.T) { testMountedShutdown(t, stop) })
	}
}

func testMountedShutdown(t *testing.T, stop string) {
	worker := os.Getenv("SSHO_TEST_MOUNT")
	if worker == "" {
		t.Skip("set SSHO_TEST_MOUNT to run a real filesystem mount")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	root := t.TempDir()
	point := filepath.Join(t.TempDir(), "mounted")
	if runtime.GOOS == "linux" {
		if err := os.Mkdir(point, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "marker"), []byte("mounted"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd, listener, config := nativeSSHCommand(t, ctx, worker)
	cmd.Args = append(cmd.Args, "--no-reconnect", "--managed", "--remote-root", "~", "--mount-point", point)
	cmd.Stderr = os.Stderr
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	link := make(chan net.Conn, 1)
	done := make(chan error, 1)
	go func() {
		done <- serveNativeSSH(listener, config, "ssho-export", func(ch ssh.Channel, raw net.Conn) error {
			link <- raw
			server := filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker))
			return serveNativeExport(ctx, server, &nativeReadHandler{home: mountTestRemotePath(root)}, ch, raw)
		})
	}()
	if _, err := io.WriteString(control, "test\nmount\n"); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(output)
	for i := 0; i < 4; i++ {
		if !lines.Scan() {
			t.Fatalf("mount stopped before readiness: %v", lines.Err())
		}
	}
	if lines.Text() != "ready" {
		t.Fatalf("unexpected response %q", lines.Text())
	}
	marker := filepath.Join(point, "marker")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "mounted" {
		t.Fatalf("mounted read %q: %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(point, "written"), []byte("updated"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "written")); err != nil || string(data) != "updated" {
		t.Fatalf("write through mount %q: %v", data, err)
	}
	// Keep a writer active through teardown and require the kernel to release it.
	file, err := os.OpenFile(filepath.Join(point, "busy"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	block := make([]byte, 65536)
	if _, err := file.Write(block); err != nil {
		file.Close()
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer file.Close()
		for ctx.Err() == nil {
			if _, err := file.WriteAt(block, 0); err != nil {
				return
			}
		}
	}()
	switch stop {
	case "disconnect":
		// Keep the owner pipe open. Only transport loss should trigger unmount.
		err = (<-link).Close()
	case "owner EOF":
		err = control.Close()
	case "SIGTERM":
		err = cmd.Process.Signal(syscall.SIGTERM)
	}
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	if stop == "disconnect" {
		want = 1
	}
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != want || ctx.Err() != nil {
		t.Fatalf("worker after %s: %v, context: %v", stop, err, ctx.Err())
	}
	select {
	case err := <-done:
		if err != nil && stop != "disconnect" {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("export did not exit")
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("writer stuck after unmount")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("mount not released: %v", err)
	}
}

func TestNativeMountSnappy(t *testing.T) {
	stats := runNativeStream(t, t.TempDir(), "snappy")
	read, written := stats[sshfx.PacketTypeRead].sent, stats[sshfx.PacketTypeWrite].received
	t.Logf("SFTP bytes for 2 MiB: read %d, write %d", read, written)
	if read <= 0 || written <= 0 || read >= 1<<20 || written >= 1<<20 {
		t.Fatalf("expected compressed DATA and WRITE packets: %v", stats)
	}
}

func TestNativeMountOpenStat(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join(root, "document"), filepath.Join(parent, "outside")} {
		if err := os.WriteFile(name, []byte("abcdef"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stats := runNativeStream(t, root, "open-stat", "--read-only")
	for _, op := range []sshfx.PacketType{sshfx.PacketTypeOpen, sshfx.PacketTypeFStat} {
		if stats[op].requests != 0 {
			t.Fatalf("unexpected round trip: %v", stats)
		}
	}
}

func TestNativeMountMovedReadHandle(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{"before": "old", "replacement": "fresh"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runNativeStream(t, root, "handle-time")
	if data, err := os.ReadFile(filepath.Join(root, "before")); err != nil || string(data) != "fresh" {
		t.Fatalf("replacement content: %q, %v", data, err)
	}
	info, err := os.Stat(filepath.Join(root, "after"))
	if err != nil || info.ModTime().Unix() != 1700000100 {
		t.Fatalf("moved file metadata: %v, %v", info, err)
	}
}

func TestNativeMountTypedRemoval(t *testing.T) {
	// Exercise Windows deletion beyond MAX_PATH as well.
	root := filepath.Join(t.TempDir(), strings.Repeat("a", 130), strings.Repeat("b", 130))
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "file"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	runNativeStream(t, root, "remove")
	if _, err := os.Stat(filepath.Join(root, "sub")); !os.IsNotExist(err) {
		t.Fatalf("directory still present or inaccessible: %v", err)
	}
}

type transferStats struct {
	requests, received, sent int64
}

func TestNativeMountCancelStreamHandshake(t *testing.T) {
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, probe)
	sys.DetachWorker(cmd)
	control, stop, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	defer stop.Close()
	handle, err := sys.InheritPipe(cmd, control)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Args = append(cmd.Args, "--stop-pipe", fmt.Sprint(handle))
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait for INIT and leave the VERSION length incomplete. Only the
	// control pipe closes, so the worker must interrupt its own read.
	var init [5]byte
	_, readErr := io.ReadFull(output, init[:])
	_, writeErr := input.Write([]byte{0})
	stop.Close()
	err = cmd.Wait()
	if readErr != nil || writeErr != nil || init[4] != 1 || ctx.Err() != nil ||
		err == nil || !strings.Contains(log.String(), "Cannot initialize ssho-export") {
		t.Fatalf("INIT %x, read %v, write %v, exit %v, context %v: %s",
			init, readErr, writeErr, err, ctx.Err(), log.String())
	}
}

func runNativeStream(t *testing.T, root, scenario string, options ...string) map[sshfx.PacketType]transferStats {
	t.Helper()
	probe, server := os.Getenv("SSHO_SFTP_PROBE"), os.Getenv("SSHO_FS_SERVER")
	if probe == "" || server == "" {
		t.Skip("set SSHO_SFTP_PROBE and SSHO_FS_SERVER")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	export := exec.CommandContext(ctx, server, append([]string{root, "--stats"}, options...)...)
	var stats bytes.Buffer
	export.Stderr = &stats
	in, err := export.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := export.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := export.Start(); err != nil {
		t.Fatal(err)
	}
	client := exec.CommandContext(ctx, probe)
	client.Env = append(os.Environ(), "SSHO_MOUNT_SCENARIO="+scenario)
	client.Stdin, client.Stdout, client.Stderr = out, in, os.Stderr
	err = client.Run()
	in.Close()
	if serverErr := export.Wait(); err != nil || serverErr != nil {
		t.Fatalf("probe %v, export %v: %s", err, serverErr, stats.String())
	}
	counts := make(map[sshfx.PacketType]transferStats)
	for line := range strings.Lines(stats.String()) {
		var op int
		var stat transferStats
		if _, err := fmt.Sscanf(line, "sftp op=%d requests=%d received=%d sent=%d",
			&op, &stat.requests, &stat.received, &stat.sent); err == nil {
			counts[sshfx.PacketType(op)] = stat
		}
	}
	if len(counts) == 0 {
		t.Fatalf("missing export counters: %s", stats.String())
	}
	return counts
}

func TestNativeMountRejectsChangedPeer(t *testing.T) {
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE")
	}
	for _, change := range []string{"key", "account", "home", "root"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			cmd, listener, config := nativeSSHCommand(t, ctx, probe)
			first, second := t.TempDir(), t.TempDir()
			root := mountTestRemotePath(first)
			if change == "root" {
				root = "~/first"
				second = first
				for _, dir := range []string{"first", "other"} {
					if err := os.Mkdir(filepath.Join(first, dir), 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			retry := &nativeReadHandler{home: mountTestRemotePath(second)}
			if change == "root" {
				retry.replaceRoot = "~/other"
			}
			cmd.Args = append(cmd.Args, "--managed", "--read-only", "--remote-root", root, "--mount-point", "reconnect-probe")
			control, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer control.Close()
			if _, err = io.WriteString(control, "test\nmount\n"); err != nil {
				t.Fatal(err)
			}
			next := config
			want := "Mount destination changed during reconnect"
			if change == "account" {
				// Only a different account is valid on the replacement server.
				other := *config
				other.PasswordCallback = func(peer ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
					if peer.User() == "other" {
						return nil, nil
					}
					return nil, fmt.Errorf("account unavailable")
				}
				next = &other
				want = "SSH authentication failed"
			}
			if change == "key" {
				_, unused, other := nativeSSHCommand(t, ctx, probe)
				unused.Close()
				next = other
				want = "SSH host key mismatch"
			}
			server := filepath.Join(filepath.Dir(probe), "ssho-export"+filepath.Ext(probe))
			done := make(chan error, 1)
			go func() {
				serveNativeProbe(ctx, server, listener, config, &nativeReadHandler{home: mountTestRemotePath(first)})
				done <- serveNativeProbe(ctx, server, listener, next, retry)
			}()
			output, err := cmd.CombinedOutput()
			listener.Close()
			serverErr := <-done
			if err == nil || ctx.Err() != nil || !bytes.Contains(output, []byte(want)) || bytes.Count(output, []byte("ready")) != 1 {
				t.Fatalf("worker %v server %v: %s", err, serverErr, output)
			}
		})
	}
}

func TestReverseMountDisconnect(t *testing.T) {
	worker := os.Getenv("SSHO_TEST_MOUNT")
	if worker == "" {
		t.Skip("set SSHO_TEST_MOUNT")
	}
	t.Run("direct", func(t *testing.T) { testReverseDisconnect(t, worker, false) })
	t.Run("managed", func(t *testing.T) { testReverseDisconnect(t, worker, true) })
}

func testReverseDisconnect(t *testing.T, worker string, managed bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "marker"), []byte("reverse"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd, listener, config := nativeSSHCommand(t, ctx, filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker)))
	cmd.Args = append(cmd.Args, "--root", root)
	command := "ssho-mount"
	if managed {
		cmd.Args = append(cmd.Args, "--managed")
		command = "ssho dial --stdio"
	}
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	link := make(chan net.Conn, 1)
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	}()
	if _, err := io.WriteString(control, "test\n"); err != nil {
		t.Fatal(err)
	}
	registration := []byte(`{"operation":"mount"}`)
	if managed {
		if err := sshio.WriteControlFrame(control, registration, 8192); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		done <- serveNativeSSH(listener, config, command, func(ch ssh.Channel, raw net.Conn) error {
			if managed {
				// The dial endpoint reads one registration before handing the stream to SFTP.
				if _, err := ch.Write([]byte{1}); err != nil {
					return err
				}
				if err := sshio.WriteControlFrame(ch, []byte("{}"), 69632); err != nil {
					return err
				}
				body, err := sshio.ReadControlFrame(ch, 8192)
				if err != nil || !bytes.Equal(body, registration) {
					return fmt.Errorf("registration %q: %v", body, err)
				}
			}
			link <- raw
			mount := exec.CommandContext(ctx, worker)
			mount.Env = append(os.Environ(), "HOME="+home)
			mount.Stdin, mount.Stdout, mount.Stderr = ch, ch, os.Stderr
			return mount.Run()
		})
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "ready ") {
		t.Fatalf("reverse mount: %q %v", line, err)
	}
	point := strings.TrimSpace(strings.TrimPrefix(line, "ready "))
	if data, err := os.ReadFile(filepath.Join(point, "marker")); err != nil || string(data) != "reverse" {
		t.Fatalf("reverse read %q: %v", data, err)
	}
	if err := (<-link).Close(); err != nil {
		t.Fatal(err)
	}
	exportErr := cmd.Wait()
	mountErr := <-done
	if ctx.Err() != nil || cmd.ProcessState == nil || exportErr == nil {
		t.Fatalf("reverse shutdown: %v %v", exportErr, mountErr)
	}
	if _, err := os.Stat(point); !os.IsNotExist(err) {
		t.Fatalf("reverse point %s not released: %v", point, err)
	}
}

func TestNativeMountInterruptedAppend(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "after"), []byte("again"), 0600); err != nil {
		t.Fatal(err)
	}
	_, handler := runNativeProbe(t, root, "reconnect-probe", false)
	data, err := os.ReadFile(filepath.Join(root, "partial"))
	if err != nil || handler.writes.Load() != 2 || !bytes.Equal(data, bytes.Repeat([]byte("x"), 256<<10)) {
		t.Fatalf("interrupted append: %d requests, %d bytes, %v", handler.writes.Load(), len(data), err)
	}
}
