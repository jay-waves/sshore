//go:build integration && (linux || windows)

package tests_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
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
	"syscall"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/tests/benchmarks/mountfs"

	"golang.org/x/crypto/ssh"
)

const (
	rpcVersion = 100
	rpcAttach  = 104
	rpcGetAttr = 24
	rpcOpenAt  = 12
	rpcWalk    = 110
	rpcClunk   = 120
	rpcRead    = 116
	rpcWrite   = 118
	rpcSetAttr = 26
)

type nativeReadHandler struct {
	pairOp                                                        byte
	replaceRoot                                                   string
	cutWrite                                                      bool
	writes                                                        atomic.Int32
	home                                                          string
	verifyUpdates                                                 bool
	opens, walks, closes, reads, lookups                          atomic.Int32
	missing, document, pathUpdates, handleUpdates, rejectedWrites atomic.Int32
}

// Only the test carrier observes requests. The real C++ export owns all file
// operations and replies, including negotiation and asynchronous notifications.
func (h *nativeReadHandler) forward(dst io.Writer, src io.Reader, disconnect func() error) error {
	buf := make([]byte, 4+1<<20)
	rejected := false
	var held []byte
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
		if h.replaceRoot != "" && frame[4] == rpcAttach {
			frame = bytes.Replace(frame, []byte("/first"), []byte(h.replaceRoot), 1)
		}
		payload := frame[9:]
		var name string
		var body []byte
		switch frame[4] {
		case rpcClunk, rpcWrite:
			if len(payload) < 8 || binary.BigEndian.Uint64(payload) == 0 {
				return fmt.Errorf("invalid file fid")
			}
		case rpcGetAttr, rpcOpenAt, rpcSetAttr:
			offset := 8 // base fid
			if frame[4] == rpcOpenAt {
				offset += 16 // newfid, flags, mode
			}
			if len(payload) < offset+4 {
				return fmt.Errorf("truncated file operand")
			}
			size := int(binary.BigEndian.Uint32(payload[offset:]))
			payload = payload[offset+4:]
			if size > len(payload) {
				return fmt.Errorf("truncated file name")
			}
			name, body = string(payload[:size]), payload[size:]
			if frame[4] == rpcSetAttr {
				if len(body) < 4 {
					return fmt.Errorf("truncated attribute options")
				}
				body = body[4:]
			}
		}
		switch frame[4] {
		case rpcGetAttr:
			h.lookups.Add(1)
			switch filepath.Base(name) {
			case "disconnect":
				return disconnect()
			case "missing":
				h.missing.Add(1)
			case "document":
				h.document.Add(1)
			}
		case rpcWalk:
			h.walks.Add(1)
		case rpcOpenAt:
			h.opens.Add(1)
			rejected = h.verifyUpdates && filepath.Base(name) == "rejected"
		case rpcRead:
			h.reads.Add(1)
		case rpcClunk:
			h.closes.Add(1)
		case rpcWrite:
			if h.cutWrite && h.writes.Add(1) == 2 {
				return disconnect()
			}
			if rejected && h.rejectedWrites.Add(1) == 2 {
				// Preserve the ID and force a permission error without writing.
				frame = frame[:24]
				binary.BigEndian.PutUint32(frame, 20)
				frame[4] = rpcGetAttr
				binary.BigEndian.PutUint64(frame[9:], 1)
				binary.BigEndian.PutUint32(frame[17:], 2)
				copy(frame[21:], "..")
				frame[23] = 1
			}
		case rpcSetAttr:
			if h.verifyUpdates && name != "" && filepath.Base(name) == "result" {
				h.pathUpdates.Add(1)
				if len(body) < 4 || binary.BigEndian.Uint32(body)&9 != 9 {
					return fmt.Errorf("split path update")
				}
			}
			if h.verifyUpdates && name == "" && len(body) >= 12 && binary.BigEndian.Uint64(body[4:]) == 4 {
				h.handleUpdates.Add(1)
				if binary.BigEndian.Uint32(body)&13 != 13 {
					return fmt.Errorf("split handle update")
				}
			}
		}
		// Hold the first request until an independent caller submits the second.
		// Forward in reverse tag order so a serial client cannot pass this probe.
		if h.pairOp != 0 && frame[4] == h.pairOp && held == nil {
			held = bytes.Clone(frame)
			continue
		}
		if _, err := dst.Write(frame); err != nil {
			return err
		}
		if held != nil && frame[4] == h.pairOp {
			if _, err := dst.Write(held); err != nil {
				return err
			}
			held = nil
		}
	}
}

func TestNativeMountConcurrentReads(t *testing.T) {
	root := t.TempDir()
	data := append(bytes.Repeat([]byte{'a'}, 8192), bytes.Repeat([]byte{'b'}, 16384)...)
	if err := os.WriteFile(filepath.Join(root, "document"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, readOnly := range []bool{false, true} {
		_, handler := runNativeProbe(t, root, "parallel-probe", readOnly)
		if handler.reads.Load() != 2 {
			t.Fatalf("readOnly=%t: expected two concurrent reads, got %d", readOnly, handler.reads.Load())
		}
		_, handler = runNativeProbe(t, root, "parallel-open", readOnly)
		if handler.opens.Load() != 2 {
			t.Fatalf("readOnly=%t: expected two concurrent opens, got %d", readOnly, handler.opens.Load())
		}
	}
}

func TestNativeMountLeaseBreak(t *testing.T) {
	server := os.Getenv("SSHO_FS_SERVER")
	if server == "" {
		t.Skip("set SSHO_FS_SERVER")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	// Separate exporters have independent handle tables. Observe the grant on
	// the wire so this test does not depend on scheduling within a 10 ms lease.
	be := binary.BigEndian
	start := func() func(byte, []byte) []byte {
		// Keep the child alive until cleanup closes stdin and checks its exit.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		cmd := exec.CommandContext(ctx, server, root)
		in, out, err := startRPC(cmd)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { out.Close() })
		t.Cleanup(func() {
			in.Close()
			if err := cmd.Wait(); err != nil {
				t.Error(err)
			}
		})
		var id uint32 = 2
		call := func(op byte, body []byte) []byte {
			id++
			frame := be.AppendUint32(nil, uint32(len(body)+5))
			frame = be.AppendUint32(append(frame, op), id)
			if _, err := in.Write(append(frame, body...)); err != nil {
				t.Fatal(err)
			}
			var header [9]byte
			if _, err := io.ReadFull(out, header[:]); err != nil {
				t.Fatal(err)
			}
			size := be.Uint32(header[:])
			if size < 5 || size > 1<<20 || be.Uint32(header[5:]) != id {
				t.Fatalf("unexpected reply header %x", header)
			}
			reply := make([]byte, size-5)
			if _, err := io.ReadFull(out, reply); err != nil {
				t.Fatal(err)
			}
			return reply
		}
		offer := be.AppendUint32(nil, 9)
		offer = append(be.AppendUint32(offer, 1<<20), 4)
		if reply := call(rpcVersion, offer); !bytes.Equal(reply, offer) {
			t.Fatalf("version negotiation: %x", reply)
		}
		rootFid := append(be.AppendUint64(nil, 1), 1)
		attached := call(rpcAttach, be.AppendUint32(rootFid, 0))
		if len(attached) < 15 || attached[13] != 1 || attached[14] != 4 {
			t.Fatalf("no lease capability: %x", attached)
		}
		return call
	}
	reader, writer := start(), start()
	open := func(flags uint32) []byte {
		body := be.AppendUint64(be.AppendUint64(nil, 1), 2)
		body = be.AppendUint32(body, flags)
		body = append(be.AppendUint32(be.AppendUint32(body, 0), 4), "file"...)
		return be.AppendUint32(be.AppendUint64(body, 0), 0) // no inline read
	}
	const attrSize = 8 + 3*4 + 13 // size, mode, times, qid
	if handle := reader(rpcOpenAt, open(3)); len(handle) != attrSize {
		t.Fatalf("unexpected OPEN reply %x", handle)
	}
	read := be.AppendUint32(be.AppendUint64(be.AppendUint64(nil, 2), 0), 3)
	version := func(want string) uint64 {
		reply := reader(rpcRead, read)
		if len(reply) != 16 || string(reply[4:7]) != want {
			t.Fatalf("expected %q, got %x", want, reply)
		}
		return be.Uint64(reply[7:])
	}
	write := func(call func(byte, []byte) []byte, value string) {
		body := be.AppendUint32(be.AppendUint64(be.AppendUint64(nil, 2), 0), 3)
		body = append(body, value...)
		if reply := call(rpcWrite, append(body, 0)); !bytes.Equal(reply, make([]byte, 4)) {
			t.Fatalf("WRITE failed: %x", reply)
		}
	}
	initial := version("old")
	write(reader, "one")
	if initial == 0 || version("one") <= initial {
		t.Fatal("single-client write did not advance the grant version")
	}
	other := writer(rpcOpenAt, open(2))
	if len(other) != attrSize {
		t.Fatalf("unexpected second OPEN reply %x", other)
	}
	write(writer, "two")
	if version("two") != 0 {
		t.Fatal("competing exporter did not revoke the read grant")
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

func nativeMountCommand(t *testing.T, ctx context.Context, worker, remote, fixture string, readOnly bool, handler *nativeReadHandler) (*exec.Cmd, func() error) {
	t.Helper()
	server := os.Getenv("SSHO_FS_SERVER")
	if server == "" {
		server = filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker))
	}
	if _, err := os.Stat(server); err != nil {
		t.Fatal(err)
	}
	cmd, sshd := nativeSSHCommand(t, ctx, worker)
	cmd.Args = append(cmd.Args, "--remote-root", remote, "--task-id", "00000001")
	if readOnly {
		cmd.Args = append(cmd.Args, "--read-only")
	}
	if fixture != "" {
		cmd.Args = append(cmd.Args, "--fixture", fixture)
	}
	done := make(chan error, 1)
	go func() {
		err := serveNativeProbe(ctx, server, sshd, handler)
		if fixture == "reconnect-probe" {
			// Cut the first connection during lookup or append.
			err = serveNativeProbe(ctx, server, sshd, handler)
		}
		done <- err
	}()
	return cmd, func() error {
		sshd.Close()
		err := <-done
		if err == io.EOF {
			return nil
		}
		return err
	}
}

func TestNativeMountCancellation(t *testing.T) {
	probe := os.Getenv("SSHO_MOUNT_PROBE")
	if probe == "" {
		t.Skip("set SSHO_MOUNT_PROBE")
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
	probe := os.Getenv("SSHO_MOUNT_PROBE")
	if probe == "" {
		t.Skip("set SSHO_MOUNT_PROBE to the ssho-mount-probe executable")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	handler := &nativeReadHandler{home: mountTestRemotePath(root), verifyUpdates: fixture == "write-probe", cutWrite: fixture == "reconnect-probe" && !readOnly}
	switch fixture {
	case "parallel-probe":
		handler.pairOp = rpcRead
	case "parallel-open":
		handler.pairOp = rpcOpenAt
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd, wait := nativeMountCommand(t, ctx, probe, "~", fixture, readOnly, handler)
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
	return output, handler
}

func serveNativeProbe(ctx context.Context, server string, sshd *testSSHD, handler *nativeReadHandler) error {
	return sshd.serveExec("ssho-export", func(stream ssh.Channel, raw net.Conn) error {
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
	wait, err := startChannelRPC(cmd, stream, func(in io.Writer) error {
		return handler.forward(in, stream, raw.Close)
	})
	if err != nil {
		return err
	}
	return wait()
}

// Model sshd's worker-facing pipes explicitly. os/exec's automatic copies
// would give the Windows worker synchronous handles.
func startRPC(cmd *exec.Cmd) (*os.File, *os.File, error) {
	childIn, input, err := sys.WorkerPipe(true)
	if err != nil {
		return nil, nil, err
	}
	defer childIn.Close()
	output, childOut, err := sys.WorkerPipe(false)
	if err != nil {
		input.Close()
		return nil, nil, err
	}
	defer childOut.Close()
	cmd.Stdin, cmd.Stdout = childIn, childOut
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return nil, nil, err
	}
	return input, output, nil
}

func startChannelRPC(cmd *exec.Cmd, stream ssh.Channel, forward func(io.Writer) error) (func() error, error) {
	cmd.Stderr = os.Stderr
	input, output, err := startRPC(cmd)
	if err != nil {
		return nil, err
	}
	done, drained := make(chan error, 1), make(chan error, 1)
	go func() {
		var err error
		if forward != nil {
			err = forward(input)
		} else {
			_, err = io.Copy(input, stream)
		}
		input.Close()
		done <- err
	}()
	go func() {
		_, err := io.Copy(stream, output)
		output.Close()
		drained <- err
	}()
	return func() error {
		err := cmd.Wait()
		writeErr := <-drained
		stream.Close()
		if readErr := <-done; readErr != nil && readErr != io.EOF {
			return readErr
		}
		if err != nil {
			return err
		}
		return writeErr
	}, nil
}

func mountTestRemotePath(local string) string {
	remote := filepath.ToSlash(local)
	if runtime.GOOS == "windows" {
		return "/" + remote
	}
	return remote
}

func readMountPoint(t *testing.T, output io.Reader) string {
	t.Helper()
	lines := bufio.NewScanner(output)
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "prepare ") || !lines.Scan() || !lines.Scan() {
		t.Fatalf("mount stopped before readiness: %v", lines.Err())
	}
	root := strings.TrimPrefix(lines.Text(), "/")
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "ready ") {
		t.Fatalf("missing volume: %q %v", lines.Text(), lines.Err())
	}
	if runtime.GOOS == "windows" {
		drive, rest, _ := strings.Cut(root, ":")
		root = strings.ToLower(drive) + rest
	}
	return filepath.Join(strings.TrimPrefix(lines.Text(), "ready "), root)
}

func mountControlPipe(t *testing.T, cmd *exec.Cmd) *os.File {
	t.Helper()
	child, control, err := sys.WorkerPipe(true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Close() })
	cmd.Stdin = child
	return control
}

type mountedFixture struct {
	destination string
	handler     *nativeReadHandler
	stop        func()
}

func startMountedFixture(t *testing.T, worker, source, remote string, readOnly bool) *mountedFixture {
	t.Helper()
	// Cleanup closes the owner pipe before cancelling the worker and export.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 45*time.Second)
	t.Cleanup(cancel)
	handler := &nativeReadHandler{home: mountTestRemotePath(source)}
	cmd, wait := nativeMountCommand(t, ctx, worker, remote, "", readOnly, handler)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	cmd.Stderr = os.Stderr
	control := mountControlPipe(t, cmd)
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	mount := &mountedFixture{handler: handler}
	mount.stop = sync.OnceFunc(func() {
		control.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("mount worker: %v", err)
		}
		if err := wait(); err != nil {
			t.Errorf("RPC peer: %v", err)
		}
	})
	t.Cleanup(mount.stop)
	if _, err := io.WriteString(control, "test\nmount\n"); err != nil {
		t.Fatal(err)
	}
	mount.destination = readMountPoint(t, output)
	return mount
}

func TestMountedWorkload(t *testing.T) {
	worker := os.Getenv("SSHO_TEST_MOUNT")
	if worker == "" {
		t.Skip("set SSHO_TEST_MOUNT for real filesystem workloads")
	}
	for _, ro := range []bool{false, true} {
		t.Run(fmt.Sprintf("readonly=%t", ro), func(t *testing.T) {
			root := t.TempDir()
			mountfs.Prepare(t, root)
			m := startMountedFixture(t, worker, root, "~", ro)
			mountfs.Exercise(t, m.destination, root, ro)
			m.stop()
			h := m.handler
			t.Logf("GETATTR=%d WALK=%d OPENAT=%d READ=%d CLUNK=%d",
				h.lookups.Load(), h.walks.Load(), h.opens.Load(), h.reads.Load(), h.closes.Load())
		})
	}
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
	if err := os.WriteFile(filepath.Join(root, "marker"), []byte("mounted"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd, sshd := nativeSSHCommand(t, ctx, worker)
	cmd.Args = append(cmd.Args, "--no-reconnect", "--task-id", "00000001", "--remote-root", "~")
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	cmd.Stderr = os.Stderr
	control := mountControlPipe(t, cmd)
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
		done <- sshd.serveExec("ssho-export", func(ch ssh.Channel, raw net.Conn) error {
			link <- raw
			server := filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker))
			return serveNativeExport(ctx, server, &nativeReadHandler{home: mountTestRemotePath(root)}, ch, raw)
		})
	}()
	if _, err := io.WriteString(control, "test\nmount\n"); err != nil {
		t.Fatal(err)
	}
	point := readMountPoint(t, output)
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
	output, handler := runNativeProbe(t, root, "inline-probe", true)
	t.Log(strings.TrimSpace(string(output)))
	// One denied open, two warm-up opens and 1,000 measured opens.
	if handler.opens.Load() != 1003 || handler.lookups.Load() != 0 ||
		handler.reads.Load() != 0 || handler.closes.Load() != 1002 {
		t.Fatalf("open=%d lookup=%d read=%d close=%d", handler.opens.Load(),
			handler.lookups.Load(), handler.reads.Load(), handler.closes.Load())
	}
}

func TestNativeMountCancelStreamHandshake(t *testing.T) {
	probe := os.Getenv("SSHO_MOUNT_PROBE")
	if probe == "" {
		t.Skip("set SSHO_MOUNT_PROBE")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, probe)
	sys.DetachWorker(cmd)
	control, stop, err := sys.WorkerPipe(true)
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
	var log bytes.Buffer
	cmd.Stderr = &log
	input, output, err := startRPC(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer output.Close()
	// Wait for TVERSION and leave the RVERSION length incomplete. Only the
	// control pipe closes, so the worker must interrupt its own read.
	var init [5]byte
	_, readErr := io.ReadFull(output, init[:])
	_, writeErr := input.Write([]byte{0})
	stop.Close()
	err = cmd.Wait()
	if readErr != nil || writeErr != nil || init[4] != rpcVersion || ctx.Err() != nil ||
		err == nil || !strings.Contains(log.String(), "Cannot initialize mount RPC") {
		t.Fatalf("INIT %x, read %v, write %v, exit %v, context %v: %s",
			init, readErr, writeErr, err, ctx.Err(), log.String())
	}
}

func TestNativeMountRejectsChangedPeer(t *testing.T) {
	probe := os.Getenv("SSHO_MOUNT_PROBE")
	if probe == "" {
		t.Skip("set SSHO_MOUNT_PROBE")
	}
	for _, change := range []string{"key", "account", "home", "root"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			cmd, sshd := nativeSSHCommand(t, ctx, probe)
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
				retry.replaceRoot = "/other"
			}
			cmd.Args = append(cmd.Args, "--task-id", "00000001", "--read-only", "--remote-root", root, "--fixture", "reconnect-probe")
			control := mountControlPipe(t, cmd)
			defer control.Close()
			if _, err := io.WriteString(control, "test\nmount\n"); err != nil {
				t.Fatal(err)
			}
			next := *sshd
			want := "Mount destination changed during reconnect"
			if change == "account" {
				// Only a different account is valid on the replacement server.
				other := *sshd.ServerConfig
				other.PasswordCallback = func(peer ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
					if peer.User() == "other" {
						return nil, nil
					}
					return nil, fmt.Errorf("account unavailable")
				}
				next.ServerConfig = &other
				want = "SSH authentication failed"
			}
			if change == "key" {
				next.ServerConfig = &ssh.ServerConfig{PasswordCallback: sshd.PasswordCallback}
				next.AddHostKey(newHostSigner(t))
				want = "SSH host key mismatch"
			}
			server := filepath.Join(filepath.Dir(probe), "ssho-export"+filepath.Ext(probe))
			done := make(chan error, 1)
			go func() {
				serveNativeProbe(ctx, server, sshd, &nativeReadHandler{home: mountTestRemotePath(first)})
				done <- serveNativeProbe(ctx, server, &next, retry)
			}()
			output, err := cmd.CombinedOutput()
			sshd.Close()
			serverErr := <-done
			if err == nil || ctx.Err() != nil || !bytes.Contains(output, []byte(want)) || bytes.Count(output, []byte("ready")) != 1 {
				t.Fatalf("worker %v server %v: %s", err, serverErr, output)
			}
		})
	}
}

func readRegistration(ch ssh.Channel, expected []byte) error {
	if _, err := ch.Write([]byte{1}); err != nil {
		return err
	}
	if err := sshio.WriteControlFrame(ch, []byte("{}"), 69632); err != nil {
		return err
	}
	body, err := sshio.ReadControlFrame(ch, 8192)
	if err != nil || !bytes.Equal(body, expected) {
		return fmt.Errorf("registration %q: %v", body, err)
	}
	return nil
}

func TestNativeMountManagedControl(t *testing.T) {
	exporter := os.Getenv("SSHO_FS_SERVER")
	if exporter == "" {
		t.Skip("set SSHO_FS_SERVER")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd, sshd := nativeSSHCommand(t, ctx, exporter)
	cmd.Args = append(cmd.Args, "--root", t.TempDir(), "--managed")
	child, control, err := sys.WorkerPipe(true)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	cmd.Stdin, cmd.Stderr = child, os.Stderr
	err = cmd.Start()
	child.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	}()
	registration := []byte(`{"operation":"mount"}`)
	done := make(chan error, 1)
	go func() {
		done <- sshd.serveExec("ssho dial --stdio", func(ch ssh.Channel, raw net.Conn) error {
			if err := readRegistration(ch, registration); err != nil {
				return err
			}
			// Keep the peer alive. Only closing control should stop the exporter.
			control.Close()
			_, err := io.Copy(io.Discard, ch)
			return err
		})
	}()
	for _, part := range []string{"te", "st\n"} {
		if _, err := io.WriteString(control, part); err != nil {
			t.Fatal(err)
		}
	}
	if err := sshio.WriteControlFrame(control, registration, 8192); err != nil {
		t.Fatal(err)
	}
	// Closing before MOUNTED is a startup failure. The worker must still
	// send EOF without waiting for the peer to disconnect.
	err = cmd.Wait()
	if ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("managed shutdown: %v, context: %v", err, ctx.Err())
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
	cmd, sshd := nativeSSHCommand(t, ctx, filepath.Join(filepath.Dir(worker), "ssho-export"+filepath.Ext(worker)))
	cmd.Args = append(cmd.Args, "--root", root)
	command := "ssho-mount"
	if managed {
		cmd.Args = append(cmd.Args, "--managed")
		command = "ssho dial --stdio"
	}
	link := make(chan net.Conn, 1)
	done := make(chan error, 1)
	cmd.Stderr = os.Stderr
	child, control, err := sys.WorkerPipe(true)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	defer child.Close()
	cmd.Stdin = child
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child.Close()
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
		done <- sshd.serveExec(command, func(ch ssh.Channel, raw net.Conn) error {
			if managed {
				if err := readRegistration(ch, registration); err != nil {
					return err
				}
			}
			link <- raw
			mount := exec.CommandContext(ctx, worker)
			mount.Env = append(os.Environ(), "HOME="+home)
			wait, err := startChannelRPC(mount, ch, nil)
			if err != nil {
				return err
			}
			return wait()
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
