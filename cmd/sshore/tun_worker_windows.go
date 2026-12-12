//go:build windows && amd64

package main

import (
	"context"
	"crypto/rand"
	"encoding/gob"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/tun"
	"golang.org/x/sys/windows"
)

// The elevated worker owns WinDivert and the SSH sessions. The account daemon
// sends only bounded control messages, so packet payloads never cross IPC.
type tunWorkerRequest struct {
	Action, ID, Directory string
	Config                resourceConfig
	Environment           []string
}

type tunWorkerResponse struct {
	Action  string           `json:",omitempty"`
	ID      string           `json:",omitempty"`
	Startup *resourceStartup `json:",omitempty"`
	Error   string           `json:",omitempty"`
}

type tunWorkerPipe struct{ handle windows.Handle }

func (p *tunWorkerPipe) Read(b []byte) (int, error) {
	return tunWorkerPipeIO(p.handle, b, false)
}

func (p *tunWorkerPipe) Write(b []byte) (int, error) {
	return tunWorkerPipeIO(p.handle, b, true)
}

func tunWorkerPipeIO(handle windows.Handle, b []byte, write bool) (int, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(event)
	overlapped := windows.Overlapped{HEvent: event}
	var n uint32
	if write {
		err = windows.WriteFile(handle, b, &n, &overlapped)
	} else {
		err = windows.ReadFile(handle, b, &n, &overlapped)
	}
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		if _, err = windows.WaitForSingleObject(event, windows.INFINITE); err == nil {
			err = windows.GetOverlappedResult(handle, &overlapped, &n, false)
		}
	}
	return int(n), err
}

func (p *tunWorkerPipe) Close() error { return windows.CloseHandle(p.handle) }

type windowsTunWorker struct {
	pipe       *tunWorkerPipe
	encoder    *gob.Encoder
	responses  chan tunWorkerResponse
	done       chan struct{}
	requestMu  sync.Mutex
	closeOnce  sync.Once
	errMu      sync.Mutex
	err        error
	sessionsMu sync.Mutex
	sessions   map[string]chan struct{}
}

func (s *windowsTunDaemon) worker(ctx context.Context) (*windowsTunWorker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil {
		select {
		case <-s.current.done:
			s.current = nil
		default:
			return s.current, nil
		}
	}
	worker, err := startWindowsTunWorker(ctx)
	if err == nil {
		s.current = worker
	}
	return worker, err
}

func startWindowsTunWorker(ctx context.Context) (*windowsTunWorker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	name := `\\.\pipe\ssho-tun-` + hex.EncodeToString(nonce[:])
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	server, err := windows.CreateNamedPipe(name16,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, 64*1024, 64*1024, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("create elevated tunnel control pipe: %w", err)
	}
	pipe := &tunWorkerPipe{handle: server}
	connected := false
	defer func() {
		if !connected {
			_ = pipe.Close()
		}
	}()
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	exe16, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return nil, err
	}
	args := windows.ComposeCommandLine([]string{"daemon", "tun-worker", name, hex.EncodeToString(nonce[:])})
	args16, err := windows.UTF16PtrFromString(args)
	if err != nil {
		return nil, err
	}
	cwd16, _ := windows.UTF16PtrFromString(mustCurrentDirectory())
	if err := windows.ShellExecute(0, verb, exe16, args16, cwd16, windows.SW_HIDE); err != nil {
		return nil, fmt.Errorf("start Windows tunnel worker: %w", err)
	}
	if err := connectElevatedPipe(ctx, server); err != nil {
		return nil, fmt.Errorf("connect Windows tunnel worker: %w", err)
	}
	connected = true
	if err := verifyElevatedWorkerIdentity(server); err != nil {
		return nil, err
	}
	worker := &windowsTunWorker{
		pipe: pipe, encoder: gob.NewEncoder(pipe),
		responses: make(chan tunWorkerResponse, 1), done: make(chan struct{}), sessions: make(map[string]chan struct{}),
	}
	read := resourceWorkerReader(pipe)
	var greeting struct{ Token string }
	if err := read(&greeting); err != nil || greeting.Token != hex.EncodeToString(nonce[:]) {
		_ = pipe.Close()
		if err == nil {
			err = errors.New("invalid Windows tunnel worker handshake")
		}
		return nil, err
	}
	go worker.readResponses(read)
	return worker, nil
}

func verifyElevatedWorkerIdentity(pipe windows.Handle) error {
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(pipe, &pid); err != nil {
		return fmt.Errorf("identify Windows tunnel worker: %w", err)
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return fmt.Errorf("open Windows tunnel worker identity: %w", err)
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return fmt.Errorf("read Windows tunnel worker identity: %w", err)
	}
	defer token.Close()
	workerUser, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("read Windows tunnel worker account: %w", err)
	}
	ownerUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("read account daemon identity: %w", err)
	}
	if !workerUser.User.Sid.Equals(ownerUser.User.Sid) {
		return errors.New("UAC must elevate the current Windows account; alternate administrator credentials are unsupported")
	}
	return nil
}

func connectElevatedPipe(ctx context.Context, pipe windows.Handle) error {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(event)
	overlapped := windows.Overlapped{HEvent: event}
	err = windows.ConnectNamedPipe(pipe, &overlapped)
	if err == nil || errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return nil
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	cancelAndWait := func() {
		_ = windows.CancelIoEx(pipe, &overlapped)
		_, _ = windows.WaitForSingleObject(event, windows.INFINITE)
		var n uint32
		_ = windows.GetOverlappedResult(pipe, &overlapped, &n, false)
	}
	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	for {
		status, waitErr := windows.WaitForSingleObject(event, 100)
		if waitErr != nil {
			cancelAndWait()
			return waitErr
		}
		if status == windows.WAIT_OBJECT_0 {
			var n uint32
			return windows.GetOverlappedResult(pipe, &overlapped, &n, false)
		}
		if err := ctx.Err(); err != nil {
			cancelAndWait()
			return err
		}
		select {
		case <-deadline.C:
			cancelAndWait()
			return errors.New("timed out waiting for UAC tunnel worker")
		default:
		}
	}
}

func mustCurrentDirectory() string {
	dir, _ := os.Getwd()
	return dir
}

func (w *windowsTunWorker) readResponses(read func(any) error) {
	defer close(w.done)
	for {
		var response tunWorkerResponse
		if err := read(&response); err != nil {
			w.errMu.Lock()
			w.err = err
			w.errMu.Unlock()
			return
		}
		if response.Action == "ended" {
			w.sessionsMu.Lock()
			if done := w.sessions[response.ID]; done != nil {
				close(done)
				delete(w.sessions, response.ID)
			}
			w.sessionsMu.Unlock()
			continue
		}
		select {
		case w.responses <- response:
		case <-w.done:
			return
		}
	}
}

func (w *windowsTunWorker) call(ctx context.Context, request tunWorkerRequest) (tunWorkerResponse, error) {
	w.requestMu.Lock()
	defer w.requestMu.Unlock()
	if err := ctx.Err(); err != nil {
		return tunWorkerResponse{}, err
	}
	select {
	case <-w.done:
		return tunWorkerResponse{}, w.workerError()
	default:
	}
	if err := w.encoder.Encode(request); err != nil {
		return tunWorkerResponse{}, err
	}
	select {
	case response := <-w.responses:
		if response.ID != request.ID {
			return tunWorkerResponse{}, errors.New("mismatched Windows tunnel worker response")
		}
		if response.Error != "" {
			return response, errors.New(response.Error)
		}
		return response, nil
	case <-w.done:
		return tunWorkerResponse{}, w.workerError()
	case <-ctx.Done():
		_ = w.pipe.Close()
		return tunWorkerResponse{}, ctx.Err()
	}
}

func (w *windowsTunWorker) workerError() error {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	if w.err != nil && !errors.Is(w.err, io.EOF) && !errors.Is(w.err, syscall.Errno(windows.ERROR_BROKEN_PIPE)) {
		return fmt.Errorf("Windows tunnel worker stopped: %w", w.err)
	}
	return errors.New("Windows tunnel worker stopped")
}

func (w *windowsTunWorker) start(ctx context.Context, config resourceConfig, directory string, env []string) (resourceStartup, error) {
	id := config.UID.String()
	done := make(chan struct{})
	w.sessionsMu.Lock()
	w.sessions[id] = done
	w.sessionsMu.Unlock()
	response, err := w.call(ctx, tunWorkerRequest{Action: "start", ID: id, Config: config, Directory: directory, Environment: env})
	if err != nil {
		w.sessionsMu.Lock()
		delete(w.sessions, id)
		w.sessionsMu.Unlock()
		return resourceStartup{}, err
	}
	if response.Startup == nil || response.ID != id {
		w.sessionsMu.Lock()
		delete(w.sessions, id)
		w.sessionsMu.Unlock()
		return resourceStartup{}, errors.New("invalid elevated tunnel startup response")
	}
	return *response.Startup, nil
}

func (w *windowsTunWorker) sessionDone(id string) <-chan struct{} {
	w.sessionsMu.Lock()
	defer w.sessionsMu.Unlock()
	if done := w.sessions[id]; done != nil {
		return done
	}
	done := make(chan struct{})
	close(done)
	return done
}

func (w *windowsTunWorker) stop(id string) error {
	_, err := w.call(context.Background(), tunWorkerRequest{Action: "stop", ID: id})
	return err
}

func (w *windowsTunWorker) close() error {
	var err error
	w.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err = w.call(ctx, tunWorkerRequest{Action: "close"})
		_ = w.pipe.Close()
	})
	return err
}

type windowsTunnelSession struct {
	cancel context.CancelFunc
	device *tun.Session
	done   chan struct{}
	once   sync.Once
}

func (s *windowsTunnelSession) close() {
	s.once.Do(func() {
		s.cancel()
		s.device.Close()
		<-s.done
	})
}

func (windowsTunnelPlatform) runWorker(args []string) (int, error) {
	if len(args) != 2 || !strings.HasPrefix(strings.ToLower(args[0]), `\\.\pipe\ssho-tun-`) || len(args[1]) != 48 {
		return 2, usage("invalid internal tunnel worker arguments")
	}
	if _, err := hex.DecodeString(args[1]); err != nil || !strings.HasSuffix(strings.ToLower(args[0]), strings.ToLower(args[1])) {
		return 2, usage("invalid internal tunnel worker arguments")
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		return 1, errors.New("tunnel worker must be started with administrator rights")
	}
	name16, err := windows.UTF16PtrFromString(args[0])
	if err != nil {
		return 1, err
	}
	var pipe windows.Handle
	deadline := time.Now().Add(30 * time.Second)
	for {
		pipe, err = windows.CreateFile(name16, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return 1, fmt.Errorf("connect to account daemon: %w", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	control := &tunWorkerPipe{handle: pipe}
	defer control.Close()
	enc, read := gob.NewEncoder(control), resourceWorkerReader(control)
	if err := enc.Encode(struct{ Token string }{args[1]}); err != nil {
		return 1, err
	}
	return serveWindowsTunWorker(enc, read)
}

func serveWindowsTunWorker(enc *gob.Encoder, read func(any) error) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var network tun.Network
	var mu sync.Mutex
	sessions := make(map[string]*windowsTunnelSession)
	var writeMu sync.Mutex
	write := func(response tunWorkerResponse) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return enc.Encode(response)
	}
	closeAll := func() {
		cancel()
		mu.Lock()
		active := make([]*windowsTunnelSession, 0, len(sessions))
		for _, session := range sessions {
			active = append(active, session)
		}
		sessions = make(map[string]*windowsTunnelSession)
		mu.Unlock()
		for _, session := range active {
			session.close()
		}
		network.Close()
	}
	defer closeAll()
	for {
		var request tunWorkerRequest
		if err := read(&request); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, syscall.Errno(windows.ERROR_BROKEN_PIPE)) {
				return 0, nil
			}
			return 1, err
		}
		response := tunWorkerResponse{ID: request.ID}
		switch request.Action {
		case "start":
			startup, session, err := startWindowsTunnelSession(ctx, &network, request)
			if err != nil {
				response.Error = cleanText(err.Error())
			} else {
				mu.Lock()
				sessions[request.ID] = session
				mu.Unlock()
				response.Startup = &startup
				go func(id string, active *windowsTunnelSession) {
					<-active.done
					_ = write(tunWorkerResponse{Action: "ended", ID: id})
				}(request.ID, session)
			}
		case "stop":
			mu.Lock()
			session := sessions[request.ID]
			delete(sessions, request.ID)
			mu.Unlock()
			if session != nil {
				session.close()
			}
		case "close":
			if err := write(response); err != nil {
				return 1, err
			}
			return 0, nil
		default:
			response.Error = "invalid tunnel worker operation"
		}
		if err := write(response); err != nil {
			return 1, err
		}
	}
}

func startWindowsTunnelSession(parent context.Context, network *tun.Network, request tunWorkerRequest) (resourceStartup, *windowsTunnelSession, error) {
	config := request.Config
	if config.Tunnel == nil || config.Tunnel.validate() != nil || config.UID == 0 || request.ID != config.UID.String() {
		return resourceStartup{}, nil, errors.New("invalid tunnel worker configuration")
	}
	service := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth, directory: request.Directory, log: io.Discard}
	ctx, cancel := context.WithCancel(parent)
	connection, device, err := openTunDevice(ctx, network, *config.Tunnel, service, request.Environment)
	if err != nil {
		cancel()
		return resourceStartup{}, nil, err
	}
	session := &windowsTunnelSession{cancel: cancel, device: device, done: make(chan struct{})}
	go func() {
		defer close(session.done)
		<-device.Done()
		device.Close()
		_ = connection.control.Close()
		_ = connection.mux.Close()
		connection.process.CloseAndWait()
	}()
	go func() {
		_, _ = io.Copy(io.Discard, connection.control)
		cancel()
	}()
	service.record.HostIP = device.Addr().String()
	service.record.PeerHostname = cleanText(service.record.PeerHostname)
	return resourceStartup{ResourceRecord: service.record}, session, nil
}

func (s *windowsTunDaemon) runForward(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, client net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	if peer, err := netip.ParseAddr(config.Tunnel.Host); err == nil && peer.IsLoopback() {
		return errors.New("tunnel requires a direct SSH connection to a usable IPv4 address")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	commit := awaitResourceCommit(jsontext.NewDecoder(io.LimitReader(client, daemonBodyLimit)), cancel)
	worker, err := s.worker(ctx)
	if err != nil {
		return err
	}
	startup, err := worker.start(ctx, config, request.Directory, request.Env)
	if err != nil {
		return err
	}
	defer worker.stop(config.UID.String())
	sessionDone := worker.sessionDone(config.UID.String())
	select {
	case <-sessionDone:
		return errors.New("tunnel stopped during startup")
	default:
	}
	if err := s.tasks.handoffResource(ctx, client, enc, task, startup.ResourceRecord, nil, commit, func(resourceStopMode) (bool, error) {
		cancel()
		return false, worker.stop(config.UID.String())
	}); err != nil {
		return err
	}
	select {
	case <-sessionDone:
		if ctx.Err() == nil {
			return errors.New("tunnel stopped unexpectedly")
		}
		return nil
	case <-worker.done:
		return worker.workerError()
	case <-ctx.Done():
		return nil
	}
}

type windowsTunDaemon struct {
	tasks   *daemonTasks
	mu      sync.Mutex
	current *windowsTunWorker
}

type windowsTunnelPlatform struct{}

func init() { tunnelBackend = windowsTunnelPlatform{} }

func (windowsTunnelPlatform) newDaemon(tasks *daemonTasks) daemonTunnel {
	return &windowsTunDaemon{tasks: tasks}
}

func (windowsTunnelPlatform) serveReverseAgent(*stdioPipe, string, peerRecord, netip.Addr) error {
	return errReverseTunUnsupported
}

func (windowsTunnelPlatform) launchForward(config resourceConfig) (ResourceRecord, error) {
	return launchResourceBackground(context.Background(), config, "")
}

func (s *windowsTunDaemon) close() {
	s.mu.Lock()
	worker := s.current
	s.current = nil
	s.mu.Unlock()
	if worker != nil {
		_ = worker.close()
	}
}
