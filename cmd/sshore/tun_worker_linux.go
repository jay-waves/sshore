//go:build linux

package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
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

func startLinuxTunWorker() (*linuxTunWorker, string, error) {
	if err := probeLinuxTunWorker(); err == nil {
		return &linuxTunWorker{}, linuxTunWorkerID, nil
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
	if os.Geteuid() != 0 {
		cmd = exec.Command("sudo", append([]string{launcher}, workerArgs...)...)
		cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("start root tunnel worker: %w", err)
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

func runLinuxTunWorkerProcess(args []string) (int, error) {
	if len(args) != 2 || !validOpaqueUID(args[0]) || !filepath.IsAbs(args[1]) || filepath.Clean(args[1]) != args[1] {
		return 2, usage("invalid internal Linux tunnel worker arguments")
	}
	if os.Geteuid() != 0 {
		return 1, errors.New("Linux tunnel worker must be started with sudo")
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
		mode, protocol, err := readLinuxTunWorkerHeader(conn, args[0])
		if err != nil {
			_ = conn.Close()
			continue
		}
		switch mode {
		case 'p':
			_ = writeFull(conn, []byte{1})
			_ = conn.Close()
		case 'c':
			_ = writeFull(conn, []byte{1})
			_ = conn.Close()
			cancel()
			_ = listener.Close()
			network.Close()
			handlers.Wait()
			return 0, nil
		case 'f', 'r':
			active.Add(1)
			handlers.Add(1)
			go func(conn net.Conn, mode byte, protocol string) {
				defer handlers.Done()
				defer active.Add(-1)
				defer conn.Close()
				if mode == 'f' {
					_, _ = runForwardTunWorker(conn, args[0], protocol, &network, ctx)
					return
				}
				transport := tun.ProtocolTCP
				if protocol == "udp" {
					transport = tun.ProtocolUDP
				}
				_ = serveReverseTunnelRoute(conn, transport, &network, ctx)
			}(conn, mode, protocol)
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

func readLinuxTunWorkerHeader(conn net.Conn, workerID string) (byte, string, error) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var header [39]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return 0, "", err
	}
	protocol := string(header[35:38])
	if string(header[:32]) != workerID || header[32] != '\n' || header[34] != '\n' || header[38] != '\n' || protocol != "tcp" && protocol != "udp" {
		return 0, "", errors.New("invalid Linux tunnel worker request")
	}
	_ = conn.SetDeadline(time.Time{})
	return header[33], protocol, nil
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

func connectLinuxTunWorker(workerID string, mode byte, protocol string) (net.Conn, error) {
	if !validOpaqueUID(workerID) || mode != 'f' && mode != 'r' && mode != 'p' && mode != 'c' || protocol != "tcp" && protocol != "udp" {
		return nil, errors.New("invalid Linux tunnel worker request")
	}
	home, err := sshoHomePath()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(home, "state", "tun-workers", workerID+".sock")
	conn, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connect to Linux tunnel worker: %w", err)
	}
	header := workerID + "\n" + string(mode) + "\n" + protocol + "\n"
	if err := writeFull(conn, []byte(header)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func probeLinuxTunWorker() error {
	conn, err := connectLinuxTunWorker(linuxTunWorkerID, 'p', "tcp")
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	var ready [1]byte
	if _, err := io.ReadFull(conn, ready[:]); err != nil {
		return err
	}
	if ready[0] != 1 {
		return errors.New("invalid Linux tunnel worker response")
	}
	return nil
}

func closeLinuxTunWorker() error {
	conn, err := connectLinuxTunWorker(linuxTunWorkerID, 'c', "tcp")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer conn.Close()
	var closed [1]byte
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, closed[:]); err != nil {
		return err
	}
	if closed[0] != 1 {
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

func serveReverseTunnelRoute(c net.Conn, protocol tun.Protocol, network *tun.Network, parent context.Context) error {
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
	session, err := network.StartReverse(ctx, protocol, tunDialer{mux: mux})
	if err != nil {
		_ = writeControlJSON(control, resourceStartup{Error: err.Error()})
		return err
	}
	defer session.Close()
	if session.Addr() != netip.MustParseAddr(tun.ReverseAddress) {
		_ = writeControlJSON(control, resourceStartup{Error: "reverse tunnel address mismatch"})
		return errors.New("reverse tunnel address mismatch")
	}
	if err := writeControlJSON(control, resourceStartup{resourceRecord: resourceRecord{HostIP: tun.ReverseAddress}}); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func runForwardTunWorker(conn net.Conn, workerID, protocol string, network *tun.Network, parent context.Context) (int, error) {
	defer conn.Close()
	dec := jsontext.NewDecoder(conn)
	enc := jsontext.NewEncoder(conn)
	var request linuxTunWorkerRequest
	if err := json.UnmarshalDecode(dec, &request); err != nil {
		return 1, err
	}
	config := request.Config
	if config.Tunnel == nil || config.Mount != nil || config.Tunnel.Reverse || config.Tunnel.WorkerID != workerID || config.Tunnel.Protocol != protocol || config.UID == 0 {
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
		_ = json.MarshalEncode(enc, resourceStartup{Error: err.Error()})
		return 1, err
	}
	defer connection.process.CloseAndWait()
	defer connection.mux.Close()
	defer device.Close()
	service.record.HostIP = device.Addr().String()
	if err := json.MarshalEncode(enc, resourceStartup{resourceRecord: service.record}); err != nil {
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
