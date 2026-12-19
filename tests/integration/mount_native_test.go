//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/jay-waves/sshore/tests/internal/mountfixture"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/localfs"
	"golang.org/x/crypto/ssh"
)

type nativeReadHandler struct {
	verifyUpdates  bool
	rejectedWrites atomic.Int32
	overlapHandler
	home          string
	disconnect    func() error
	missing       atomic.Int32
	document      atomic.Int32
	pathUpdates   atomic.Int32
	handleUpdates atomic.Int32
}

// The probe reads this subrange immediately after filling the local read window.
// A cache hit needs no second request, even when the server cannot satisfy it.
type nativeCacheFile struct{ sftp.FileHandler }

func (f nativeCacheFile) ReadAt(data []byte, offset int64) (int, error) {
	if offset == mnt.SFTPDataLength+3 && len(data) == 2 {
		return 0, fmt.Errorf("unexpected read of cached subrange")
	}
	return f.FileHandler.ReadAt(data, offset)
}

func (h *nativeReadHandler) RealPath(ctx context.Context, req *sshfx.RealPathPacket) (string, error) {
	if req.Path == "." {
		return h.home, nil
	}
	return h.ServerHandler.RealPath(ctx, req)
}

func (h *nativeReadHandler) SetStat(ctx context.Context, req *sshfx.SetStatPacket) error {
	if h.verifyUpdates && filepath.Base(req.Path) == "result" {
		h.pathUpdates.Add(1)
		if !req.Attrs.HasSize() || !req.Attrs.HasACModTime() {
			return fmt.Errorf("split path update")
		}
	}
	return h.ServerHandler.SetStat(ctx, req)
}

type rejectedWriteFile struct {
	sftp.FileHandler
	requests *atomic.Int32
}

func (f rejectedWriteFile) WriteAt(data []byte, offset int64) (int, error) {
	f.requests.Add(1)
	if offset == 32<<10 {
		return 0, os.ErrPermission
	}
	return f.FileHandler.WriteAt(data, offset)
}

type nativeWriteFile struct {
	sftp.SetStatFileHandler
	updates *atomic.Int32
}

func (f nativeWriteFile) SetStat(attrs *sshfx.Attributes) error {
	if attrs.HasSize() && attrs.GetSize() == 4 {
		f.updates.Add(1)
		if !attrs.HasPermissions() || !attrs.HasACModTime() {
			return fmt.Errorf("split handle update")
		}
	}
	return f.SetStatFileHandler.SetStat(attrs)
}

func (h *nativeReadHandler) Open(ctx context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	if h.later == nil {
		if !h.verifyUpdates {
			return h.ServerHandler.Open(ctx, req)
		}
		file, err := h.ServerHandler.Open(ctx, req)
		if err != nil {
			return nil, err
		}
		if filepath.Base(req.Filename) == "rejected" {
			return rejectedWriteFile{file, &h.rejectedWrites}, nil
		}
		return nativeWriteFile{file.(sftp.SetStatFileHandler), &h.handleUpdates}, nil
	}
	file, err := h.overlapHandler.Open(ctx, req)
	if err != nil {
		return nil, err
	}
	return nativeCacheFile{file}, nil
}

func (h *nativeReadHandler) LStat(ctx context.Context, req *sshfx.LStatPacket) (*sshfx.Attributes, error) {
	switch filepath.Base(req.Path) {
	case "disconnect":
		if h.disconnect != nil {
			_ = h.disconnect()
			return nil, io.EOF
		}
	case "missing":
		h.missing.Add(1)
	case "document":
		h.document.Add(1)
	}
	return h.ServerHandler.LStat(ctx, req)
}

func TestNativeMountPipeline(t *testing.T) {
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE to the ssho-sftp-probe executable")
	}
	root := t.TempDir()
	// Exercise compressed, raw and partial chunks across the language boundary.
	payload := make([]byte, 2*mnt.SFTPDataLength+23)
	rand.Read(payload[mnt.SFTPDataLength : 2*mnt.SFTPDataLength])
	var framed bytes.Buffer
	writer := snappy.NewBufferedWriter(&framed)
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(t.TempDir(), "go.snappy")
	if err := os.WriteFile(fixture, framed.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 10*mnt.SFTPDataLength+23)
	for i := range data {
		data[i] = byte(i / mnt.SFTPDataLength)
	}
	if err := os.WriteFile(filepath.Join(root, "document"), data, 0600); err != nil {
		t.Fatal(err)
	}
	output, handler := runNativeProbe(t, probe, root, fixture, true)
	decoded, err := io.ReadAll(snappy.NewReader(bytes.NewReader(output)))
	if err != nil || !bytes.Equal(decoded, payload) {
		t.Fatalf("C++ Snappy stream returned %d bytes: %v", len(decoded), err)
	}
	if handler.document.Load() != 0 || handler.missing.Load() != 1 {
		t.Fatalf("unexpected LSTAT requests after READDIR: document=%d, missing=%d",
			handler.document.Load(), handler.missing.Load())
	}
}

func TestNativeMountWritesByDefault(t *testing.T) {
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE to the ssho-sftp-probe executable")
	}
	root := t.TempDir()
	_, handler := runNativeProbe(t, probe, root, "write-probe", false)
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
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE to the ssho-sftp-probe executable")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "after"), []byte("again"), 0600); err != nil {
		t.Fatal(err)
	}
	output, _ := runNativeProbe(t, probe, root, "reconnect-probe", true)
	if strings.ReplaceAll(string(output), "\r\n", "\n") != "ready\n" {
		t.Fatalf("expected one ready across two sessions, got %q", output)
	}
}

func nativeMountCommand(t *testing.T, ctx context.Context, worker, remote, point string, readOnly bool, handler *nativeReadHandler) (*exec.Cmd, func() error) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, secret []byte) (*ssh.Permissions, error) {
		if !bytes.Equal(secret, []byte("test")) {
			return nil, fmt.Errorf("unexpected password")
		}
		return nil, nil
	}}
	config.AddHostKey(host)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		err := serveNativeProbe(listener, config, handler)
		if point == "reconnect-probe" {
			// The first connection is deliberately cut mid-LSTAT.
			err = serveNativeProbe(listener, config, &nativeReadHandler{home: handler.home})
		}
		done <- err
	}()
	pin := fmt.Sprintf("%x", sha256.Sum256(host.PublicKey().Marshal()))
	cmd := exec.CommandContext(ctx, worker, "--ssh-host", "127.0.0.1", "--ssh-port", fmt.Sprint(listener.Addr().(*net.TCPAddr).Port),
		"--user", "test", "--auth", "password", "--secret-stdin", "--host-key-sha256", pin,
		"--managed", "--remote-root", remote)
	if point != "" {
		cmd.Args = append(cmd.Args, "--mount-point", point)
	}
	if readOnly {
		cmd.Args = append(cmd.Args, "--read-only")
	}
	t.Cleanup(func() { listener.Close() })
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

func runNativeProbe(t *testing.T, probe, root, fixture string, readOnly bool) ([]byte, *nativeReadHandler) {
	t.Helper()
	handler := &nativeReadHandler{home: mountTestRemotePath(root), verifyUpdates: fixture == "write-probe"}
	if readOnly {
		handler.later = make(chan struct{})
	}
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
	for _, want := range []string{"prepare probe-host 127.0.0.1 " + platform, handler.home, handler.home} {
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
	if readOnly && (metrics["read_hits"] != float64(1) || metrics["stat_hits"] != float64(2) || metrics["list_hits"] != float64(1)) {
		t.Fatalf("unexpected worker cache counters: %v", metrics)
	}
	if !readOnly && metrics["write_bytes"] != float64(96*1024+3) {
		t.Fatalf("unexpected worker write counters: %v", metrics)
	}
	return output, handler
}

func serveNativeProbe(listener net.Listener, config *ssh.ServerConfig, handler *nativeReadHandler) error {
	raw, err := listener.Accept()
	if err != nil {
		return err
	}
	defer raw.Close()
	handler.disconnect = raw.Close
	raw.SetDeadline(time.Now().Add(60 * time.Second))
	conn, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return err
	}
	defer conn.Close()
	go ssh.DiscardRequests(requests)
	query, ok := <-channels
	if !ok || query.ChannelType() != "session" {
		return fmt.Errorf("expected hostname session")
	}
	command, requests, err := query.Accept()
	if err != nil {
		return err
	}
	request, ok := <-requests
	if !ok || request.Type != "exec" || !bytes.Equal(request.Payload, ssh.Marshal(struct{ Command string }{"hostname"})) {
		return fmt.Errorf("expected hostname query")
	}
	if err := request.Reply(true, nil); err != nil {
		return err
	}
	if _, err := io.WriteString(command, "probe-host\r\n"); err != nil {
		return err
	}
	command.Close()
	ch, ok := <-channels
	if !ok || ch.ChannelType() != "session" {
		return fmt.Errorf("expected SSH session")
	}
	stream, reqs, err := ch.Accept()
	if err != nil {
		return err
	}
	req, ok := <-reqs
	if !ok || req.Type != "subsystem" || !bytes.Equal(req.Payload, ssh.Marshal(struct{ Name string }{"sftp"})) {
		return fmt.Errorf("expected SFTP subsystem")
	}
	if err := req.Reply(true, nil); err != nil {
		return err
	}
	server := sftp.Server{
		Handler: handler, Debug: io.Discard, ParallelReads: true,
		MaxDataLength: mnt.SFTPDataLength,
	}
	return server.Serve(stream)
}

type overlapHandler struct {
	localfs.ServerHandler
	later chan struct{}
}

func (h *overlapHandler) Open(ctx context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	file, err := h.ServerHandler.Open(ctx, req)
	if err != nil {
		return nil, err
	}
	return &overlapFile{FileHandler: file, later: h.later}, nil
}

type overlapFile struct {
	once sync.Once
	sftp.FileHandler
	later chan struct{}
}

func (f *overlapFile) ReadAt(b []byte, off int64) (int, error) {
	// Release the first read only when the second has reached the filesystem.
	if off == 0 {
		select {
		case <-f.later:
		case <-time.After(2 * time.Second):
			return 0, os.ErrDeadlineExceeded
		}
	} else {
		f.once.Do(func() { close(f.later) })
	}
	return f.FileHandler.ReadAt(b, off)
}

func mountTestRemotePath(local string) string {
	remote := filepath.ToSlash(local)
	if runtime.GOOS == "windows" {
		return "/" + remote
	}
	return remote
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
		if stats[op] != 0 {
			t.Fatalf("unexpected round trip: %v", stats)
		}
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

func runNativeStream(t *testing.T, root, scenario string, options ...string) map[sshfx.PacketType]int64 {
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
	client := exec.CommandContext(ctx, probe, append([]string{"--stdio", scenario}, options...)...)
	client.Stdin, client.Stdout, client.Stderr = out, in, os.Stderr
	err = client.Run()
	in.Close()
	if serverErr := export.Wait(); err != nil || serverErr != nil {
		t.Fatalf("probe %v, export %v: %s", err, serverErr, stats.String())
	}
	counts := make(map[sshfx.PacketType]int64)
	for line := range strings.Lines(stats.String()) {
		var op int
		var n int64
		if _, err := fmt.Sscanf(line, "sftp op=%d requests=%d", &op, &n); err == nil {
			counts[sshfx.PacketType(op)] = n
		}
	}
	if len(counts) == 0 {
		t.Fatalf("missing export counters: %s", stats.String())
	}
	return counts
}
