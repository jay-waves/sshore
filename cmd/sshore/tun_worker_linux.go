//go:build linux

package main

import (
	"bufio"
	"context"
	"encoding/gob"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
)

const (
	linuxTunWorkerStartupTimeout = 10 * time.Second
	linuxTunWorkerIdleTimeout    = 10 * time.Minute
	linuxTunWorkerID             = "00000000000000000000000000000000"
)

type linuxTunWorker struct {
	cmd     *exec.Cmd
	done    chan error
	started bool
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (s bufferedConn) Read(b []byte) (int, error)         { return s.reader.Read(b) }
func (s bufferedConn) WriteTo(w io.Writer) (int64, error) { return s.reader.WriteTo(w) }

func startLinuxTunWorker() (*linuxTunWorker, string, error) {
	if err := probeLinuxTunWorker(); err == nil {
		return &linuxTunWorker{}, linuxTunWorkerID, nil
	}
	if err := requireLinuxTunCapabilities(); err != nil {
		return nil, "", err
	}
	token := linuxTunWorkerID
	removeStaleTunWorkerSocket(token)
	home, err := sshoHomePath()
	if err != nil {
		return nil, "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, "", err
	}
	launcher, err := exec.LookPath("setsid")
	if err != nil {
		return nil, "", fmt.Errorf("start Linux tunnel worker: setsid is required: %w", err)
	}
	args := []string{"daemon", "tun-worker", token, home}
	workerArgs := append([]string{exe}, args...)
	cmd := exec.Command(launcher, workerArgs...)
	cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
	if _, err := prepareStateDir(home, "state"); err != nil {
		return nil, "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("start Linux tunnel worker: %w", err)
	}
	worker := &linuxTunWorker{cmd: cmd, started: true}
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err == nil && strings.TrimSpace(line) != token {
			err = errors.New("invalid Linux tunnel worker handshake")
		}
		ready <- err
	}()
	timer := time.NewTimer(linuxTunWorkerStartupTimeout)
	defer timer.Stop()
	select {
	case err := <-ready:
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if probeErr := probeLinuxTunWorker(); probeErr == nil {
				return &linuxTunWorker{}, linuxTunWorkerID, nil
			}
			return nil, "", fmt.Errorf("start Linux tunnel worker: %w", err)
		}
	case <-timer.C:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, "", errors.New("Linux tunnel worker startup timed out")
	}
	worker.done = make(chan error, 1)
	go func() { worker.done <- cmd.Wait() }()
	return worker, token, nil
}

func hasLinuxTunCapabilities() bool {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(status), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "CapEff:" {
			capabilities, err := strconv.ParseUint(fields[1], 16, 64)
			const required = uint64(1<<12 | 1<<39) // CAP_NET_ADMIN | CAP_BPF
			return err == nil && capabilities&required == required
		}
	}
	return false
}

func requireLinuxTunCapabilities() error {
	if os.Geteuid() == 0 || hasLinuxTunCapabilities() {
		return nil
	}
	return errors.New("Linux tunnel worker requires CAP_BPF and CAP_NET_ADMIN on ssho; the installer normally grants these capabilities")
}

func (w *linuxTunWorker) stop() {
	if w == nil || !w.started || w.cmd == nil || w.cmd.Process == nil {
		return
	}
	_ = closeLinuxTunWorker()
	select {
	case <-w.done:
	case <-time.After(3 * time.Second):
		_ = w.cmd.Process.Kill()
		<-w.done
	}
}

func (w *linuxTunWorker) detach() { w.cmd = nil }

func (linuxTunnelPlatform) runWorker(args []string) (int, error) {
	if len(args) != 2 || !validOpaqueUID(args[0]) || !filepath.IsAbs(args[1]) || filepath.Clean(args[1]) != args[1] {
		return 2, usage("invalid internal Linux tunnel worker arguments")
	}
	if err := requireLinuxTunCapabilities(); err != nil {
		return 1, err
	}
	if err := os.Setenv("SSHO_HOME", args[1]); err != nil {
		return 1, err
	}
	listener, path, err := listenLinuxTunWorker(args[0])
	if err != nil {
		return 1, err
	}
	defer listener.Close()
	defer os.Remove(path)
	if _, err := fmt.Fprintln(os.Stdout, args[0]); err != nil {
		return 1, err
	}
	_ = os.Stdin.Close()
	_ = os.Stdout.Close()
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		_ = os.Stderr.Close()
		os.Stderr = null
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var network tun.Network
	var handlers sync.WaitGroup
	var active atomic.Int32
	for {
		_ = listener.SetDeadline(time.Now().Add(linuxTunWorkerIdleTimeout))
		conn, err := listener.Accept()
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() && active.Load() == 0 {
				break
			}
			if errors.Is(err, net.ErrClosed) {
				break
			}
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			cancel()
			network.Close()
			handlers.Wait()
			return 1, err
		}
		var request linuxTunWorkerRequest
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		// Keep any bytes Gob reads ahead when a reverse request switches to the mux.
		reader := bufio.NewReader(conn)
		if err := gob.NewDecoder(reader).Decode(&request); err != nil || request.WorkerID != args[0] || request.Mode != 'f' && request.Mode != 'r' && request.Mode != 'p' && request.Mode != 'c' || request.Protocol != "tcp" && request.Protocol != "udp" {
			_ = conn.Close()
			continue
		}
		_ = conn.SetDeadline(time.Time{})
		switch request.Mode {
		case 'p':
			_ = gob.NewEncoder(conn).Encode(true)
			_ = conn.Close()
		case 'c':
			_ = gob.NewEncoder(conn).Encode(true)
			_ = conn.Close()
			cancel()
			_ = listener.Close()
			network.Close()
			handlers.Wait()
			return 0, nil
		case 'f', 'r':
			active.Add(1)
			handlers.Add(1)
			go func(conn net.Conn, request linuxTunWorkerRequest) {
				defer handlers.Done()
				defer active.Add(-1)
				defer conn.Close()
				if request.Mode == 'f' {
					_, _ = runForwardTunWorker(conn, request, &network, ctx)
					return
				}
				transport := tun.ProtocolTCP
				if request.Protocol == "udp" {
					transport = tun.ProtocolUDP
				}
				_ = serveReverseTunnelRoute(conn, transport, request.Resource, &network, ctx)
			}(bufferedConn{Conn: conn, reader: reader}, request)
		default:
			_ = conn.Close()
		}
	}
	cancel()
	_ = listener.Close()
	network.Close()
	handlers.Wait()
	return 0, nil
}

func listenLinuxTunWorker(token string) (*net.UnixListener, string, error) {
	uidValue := os.Getenv("SUDO_UID")
	if uidValue == "" {
		uidValue = strconv.Itoa(os.Getuid())
	}
	uid, err := strconv.ParseUint(uidValue, 10, 32)
	if err != nil {
		return nil, "", errors.New("invalid invoking user")
	}
	gidValue := os.Getenv("SUDO_GID")
	if gidValue == "" {
		gidValue = strconv.Itoa(os.Getgid())
	}
	gid, err := strconv.ParseUint(gidValue, 10, 32)
	if err != nil {
		return nil, "", errors.New("invalid invoking group")
	}
	home, err := sshoHomePath()
	if err != nil {
		return nil, "", err
	}
	state := filepath.Join(home, "state")
	stateInfo, err := os.Lstat(state)
	if err != nil || !stateInfo.IsDir() || stateInfo.Mode()&os.ModeSymlink != 0 {
		return nil, "", errors.New("tunnel worker requires the account's existing SSHO state directory")
	}
	stateOwner, ok := stateInfo.Sys().(*syscall.Stat_t)
	if !ok || uint64(stateOwner.Uid) != uid {
		return nil, "", errors.New("SSHO state directory is not owned by the invoking user")
	}
	dir := filepath.Join(state, "tun-workers")
	if err := os.Mkdir(dir, 0700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, "", errors.New("invalid tunnel worker directory")
	}
	dirOwner, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || uint64(dirOwner.Uid) != uid && dirOwner.Uid != 0 {
		return nil, "", errors.New("tunnel worker directory is not owned by the invoking user")
	}
	if err := os.Chown(dir, int(uid), int(gid)); err != nil {
		return nil, "", err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, "", err
	}
	path := filepath.Join(dir, token+".sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, "", err
	}
	if err := os.Chown(path, int(uid), int(gid)); err != nil {
		listener.Close()
		return nil, "", err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, "", err
	}
	return listener, path, nil
}

func connectLinuxTunWorker(request linuxTunWorkerRequest) (net.Conn, error) {
	if !validOpaqueUID(request.WorkerID) || request.Mode != 'f' && request.Mode != 'r' && request.Mode != 'p' && request.Mode != 'c' || request.Protocol != "tcp" && request.Protocol != "udp" {
		return nil, errors.New("invalid Linux tunnel worker request")
	}
	home, err := sshoHomePath()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(home, "state", "tun-workers", request.WorkerID+".sock")
	conn, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connect to Linux tunnel worker: %w", err)
	}
	if err := gob.NewEncoder(conn).Encode(request); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func probeLinuxTunWorker() error {
	conn, err := connectLinuxTunWorker(linuxTunWorkerRequest{WorkerID: linuxTunWorkerID, Mode: 'p', Protocol: "tcp"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	var ready bool
	if err := gob.NewDecoder(conn).Decode(&ready); err != nil {
		return err
	}
	if !ready {
		return errors.New("invalid Linux tunnel worker response")
	}
	return nil
}

func closeLinuxTunWorker() error {
	conn, err := connectLinuxTunWorker(linuxTunWorkerRequest{WorkerID: linuxTunWorkerID, Mode: 'c', Protocol: "tcp"})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	var closed bool
	if err := gob.NewDecoder(conn).Decode(&closed); err != nil {
		return err
	}
	if !closed {
		return errors.New("invalid Linux tunnel worker shutdown response")
	}
	return nil
}

func removeStaleTunWorkerSocket(workerID string) {
	home, err := sshoHomePath()
	if err != nil {
		return
	}
	path := filepath.Join(home, "state", "tun-workers", workerID+".sock")
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	uid := uint32(os.Getuid())
	if os.Geteuid() == 0 && os.Getenv("SUDO_UID") != "" {
		parsed, parseErr := strconv.ParseUint(os.Getenv("SUDO_UID"), 10, 32)
		if parseErr != nil {
			return
		}
		uid = uint32(parsed)
	}
	if owner.Uid == uid {
		_ = os.Remove(path)
	}
}

func serveReverseTunnelRoute(c net.Conn, protocol tun.Protocol, resource tun.Resource, network *tun.Network, parent context.Context) error {
	mux, err := sshio.NewStreamMux(c, false)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	defer control.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, control)
		cancel()
	}()
	session, err := network.Start(ctx, resource, protocol, tunDialer{mux: mux})
	if err != nil {
		_ = writeControlJSON(control, resourceStartup{Error: err.Error()})
		return err
	}
	defer session.Close()
	if err := writeControlJSON(control, resourceStartup{ResourceRecord: ResourceRecord{HostIP: session.Addr().String()}}); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func runForwardTunWorker(conn net.Conn, request linuxTunWorkerRequest, network *tun.Network, parent context.Context) (int, error) {
	defer conn.Close()
	enc := gob.NewEncoder(conn)
	config := request.Config
	if config.Tunnel == nil || config.Mount != nil || config.Tunnel.Reverse || config.Tunnel.WorkerID != request.WorkerID || config.Tunnel.Protocol != request.Protocol || config.UID == 0 {
		return 1, errors.New("invalid Linux tunnel worker configuration")
	}
	if err := config.Tunnel.validate(); err != nil {
		return 1, err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	service := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth, directory: request.Directory, log: os.Stderr}
	connection, device, err := openTunDevice(ctx, network, *config.Tunnel, service, request.Environment)
	if err != nil {
		_ = enc.Encode(resourceStartup{Error: err.Error()})
		return 1, err
	}
	defer connection.process.CloseAndWait()
	defer connection.mux.Close()
	defer device.Close()
	service.record.HostIP = device.Addr().String()
	if err := enc.Encode(resourceStartup{ResourceRecord: service.record}); err != nil {
		return 1, err
	}
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		cancel()
	}()
	go func() {
		_, _ = io.Copy(io.Discard, connection.control)
		cancel()
	}()
	<-device.Done()
	return 0, nil
}

type linuxTunnelPlatform struct{}

func init() { tunnelBackend = linuxTunnelPlatform{} }

type linuxTunDaemon struct{ tasks *daemonTasks }

func (linuxTunnelPlatform) newDaemon(tasks *daemonTasks) daemonTunnel {
	return linuxTunDaemon{tasks: tasks}
}

func (linuxTunnelPlatform) serveReverseAgent(c *stdioPipe, protocol string, peer peerRecord, target netip.Addr) error {
	worker, workerID, err := startLinuxTunWorker()
	if err != nil {
		return err
	}
	defer worker.stop()
	carrier, err := sshio.NewStreamMux(c, false)
	if err != nil {
		return err
	}
	defer carrier.Close()
	control, err := carrier.AcceptStream()
	if err != nil {
		return err
	}
	defer control.Close()
	if err := writeResourceReady(control); err != nil {
		return err
	}
	release := beginIncomingTask(peer, func() { _ = carrier.Close() })
	defer release()
	workerConn, err := connectLinuxTunWorker(linuxTunWorkerRequest{WorkerID: workerID, Mode: 'r', Protocol: protocol, Resource: tun.Resource{Host: peer.AccountID, Target: target, Reverse: true}})
	if err != nil {
		return err
	}
	defer workerConn.Close()
	data, err := carrier.OpenStream()
	if err != nil {
		return err
	}
	defer data.Close()
	worker.detach()
	relayRoute(data, workerConn)
	return nil
}

func (linuxTunDaemon) close() { _ = closeLinuxTunWorker() }

func (linuxTunnelPlatform) launchForward(config resourceConfig) (ResourceRecord, error) {
	worker, id, err := startLinuxTunWorker()
	if err != nil {
		return ResourceRecord{}, err
	}
	config.Tunnel.WorkerID = id
	record, err := launchResourceBackground(context.Background(), config, "")
	if err != nil {
		worker.stop()
		return ResourceRecord{}, err
	}
	worker.detach()
	return record, nil
}

type linuxTunWorkerRequest struct {
	Resource    tun.Resource
	WorkerID    string
	Mode        byte
	Protocol    string
	Config      resourceConfig
	Directory   string
	Environment []string
}

func (s linuxTunDaemon) runForward(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, _ io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	n := *config.Tunnel
	if err := n.validate(); err != nil {
		return err
	}
	if !validOpaqueUID(n.WorkerID) {
		return errors.New("Linux tunnel requires its capability-enabled worker")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dec := jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit))
	commit := awaitResourceCommit(dec, cancel)
	requestData := linuxTunWorkerRequest{WorkerID: n.WorkerID, Mode: 'f', Protocol: n.Protocol, Config: config, Directory: request.Directory, Environment: request.Env}
	worker, err := connectLinuxTunWorker(requestData)
	if err != nil {
		return err
	}
	defer worker.Close()
	var startup resourceStartup
	if err := gob.NewDecoder(io.LimitReader(worker, daemonBodyLimit)).Decode(&startup); err != nil {
		return fmt.Errorf("Linux tunnel worker startup: %w", err)
	}
	if startup.Error != "" {
		return errors.New(startup.Error)
	}
	if startup.UID != config.UID {
		return errors.New("invalid Linux tunnel worker startup record")
	}
	workerDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, worker)
		workerDone <- err
	}()
	stopped := make(chan struct{})
	var stopOnce sync.Once
	stopWorker := func() error {
		stopOnce.Do(func() { close(stopped) })
		return worker.Close()
	}
	if err := s.tasks.handoffResource(ctx, client, enc, task, startup.ResourceRecord, nil, commit, func(resourceStopMode) (bool, error) {
		return false, stopWorker()
	}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		_ = stopWorker()
		return nil
	case err := <-workerDone:
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-stopped:
			return nil
		default:
		}
		if err != nil {
			return fmt.Errorf("Linux tunnel worker stopped: %w", err)
		}
		return errors.New("Linux tunnel worker stopped unexpectedly")
	}
}
