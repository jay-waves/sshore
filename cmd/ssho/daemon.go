package main

import (
	"context"
	"crypto/subtle"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/lesismal/arpc"
	arpclog "github.com/lesismal/arpc/log"
	"golang.org/x/term"
)

func daemonDirectory() (string, error) {
	home, err := sshoHomePath()
	if err != nil {
		return "", err
	}
	return prepareStateDir(home, "daemon")
}

// Open the existing account lock without creating state or taking ownership.
func openDaemonOwner(dir string) (*sys.FileLock, error) {
	owner, err := os.OpenFile(filepath.Join(dir, "owner.lock"), os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := sys.CheckPrivateStatePath(owner.Name(), false); err != nil {
		owner.Close()
		return nil, fmt.Errorf("validate account owner lock: %w", err)
	}
	return sys.NewFileLock(owner), nil
}

// Daemon ownership follows the authenticated OS account, independently of runtime state.
func daemonLocation() (string, error) {
	home, err := sshoHomePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "daemon"), nil
}

// Daemon identifies the account process that holds the owner lock.
type Daemon struct {
	DaemonEndpoint
	UID        string `json:",omitempty"`
	ManagerPID int
	Directory  string
}

type daemonStartup struct {
	Daemon Daemon
	Error  string
}

// Reads never start a manager or create locator/lock files. The owner lock,
// rather than a leftover locator, establishes whether pending state exists.
func existingDaemon() (Daemon, error) {
	return findDaemonWithin(time.Second)
}

func findDaemonWithin(wait time.Duration) (Daemon, error) {
	dir, err := daemonLocation()
	if err != nil {
		return Daemon{}, err
	}
	owner, err := openDaemonOwner(dir)
	if err != nil {
		return Daemon{}, err
	}
	defer owner.Close()
	path := filepath.Join(dir, "daemon.json")
	for until := time.Now().Add(wait); ; {
		if err := owner.TryLock(); err == nil {
			return Daemon{}, os.ErrNotExist
		} else if !errors.Is(err, sys.ErrFileLockBusy) {
			return Daemon{}, err
		}
		record, err := readDaemon(path)
		if err == nil {
			return record, nil
		}
		if !os.IsNotExist(err) {
			return record, fmt.Errorf("read account daemon endpoint %s: %w", path, err)
		}
		if wait == 0 {
			return record, err
		}
		// Startup publishes the endpoint after taking ownership. Exit removes it
		// before releasing ownership. Recheck both under the same account scope.
		if time.Now().After(until) {
			return record, errors.New("account daemon owns its lock but its endpoint is unavailable")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func daemonFileLock(name string) (*sys.FileLock, error) {
	dir, err := daemonDirectory()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name+".lock")
	return tryPrivateFileLock(path)
}

func ensureLocalDaemonContext(ctx context.Context, executable ...string) (Daemon, error) {
	if err := ctx.Err(); err != nil {
		return Daemon{}, err
	}
	var empty Daemon
	deadline := time.Now().Add(10 * time.Second)
	var lock *sys.FileLock
	var err error
	for {
		lock, err = daemonFileLock("startup")
		if err == nil {
			break
		}
		if !errors.Is(err, sys.ErrFileLockBusy) || time.Now().After(deadline) {
			return empty, err
		}
		select {
		case <-ctx.Done():
			return empty, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer lock.Close()
	record, err := existingDaemon()
	if os.IsNotExist(err) {
		return launchLocalDaemonContext(ctx, executable...)
	}
	if err != nil {
		return empty, err
	}
	return record, checkPeerProtocol(record.ProtocolVersion, "local daemon")
}

func newDaemon() (Daemon, error) {
	root, err := statePath("")
	if err != nil {
		return Daemon{}, err
	}
	return Daemon{UID: newOpaqueUID(), DaemonEndpoint: DaemonEndpoint{ProtocolVersion: protocolVersion, Token: resourceToken()}, Directory: root}, nil
}

func runDaemon() (result error) {
	stopHangups := sys.ProtectDaemonHangups()
	defer stopHangups()
	standalone := term.IsTerminal(int(os.Stdin.Fd()))
	enc := jsontext.NewEncoder(os.Stdout)
	defer func() {
		if result != nil && !standalone {
			_ = json.MarshalEncode(enc, daemonStartup{Error: result.Error()})
		}
	}()
	dec := jsontext.NewDecoder(io.LimitReader(os.Stdin, 16*1024))
	var record Daemon
	if !standalone {
		if err := json.UnmarshalDecode(dec, &record); err != nil {
			if err != io.EOF {
				return err
			}
			standalone = true
		}
	}
	if standalone {
		var err error
		record, err = newDaemon()
		if err != nil {
			return err
		}
	}
	if !validOpaqueUID(record.UID) || record.ProtocolVersion != protocolVersion || len(record.Token) != 64 || !filepath.IsAbs(record.Directory) {
		return fmt.Errorf("invalid daemon startup")
	}
	dir, err := daemonDirectory()
	if err != nil {
		return err
	}
	owner, err := tryPrivateFileLock(filepath.Join(dir, "owner.lock"))
	if err != nil {
		return err
	}
	defer owner.Close()
	// All local PTY workers inherit this scope. A pre-delegated daemon can
	// still run shells without a user bus, so let the worker check access.
	scopeErr := sys.DelegateDaemonScope()
	path := filepath.Join(dir, "daemon.json")
	// Withdraw a stale endpoint under the owner lock before publishing ours.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	control, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer control.Close()
	record.ControlAddress = control.Addr().String()
	data, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer data.Close()
	record.DataAddress = data.Addr().String()
	record.ManagerPID = os.Getpid()
	log, err := openDaemonLog()
	if err != nil {
		return err
	}
	defer log.Close()
	logger := logutil.New(log)
	if scopeErr != nil {
		logger.Warn("could not request delegated user scope", "error", scopeErr)
	}
	tasks := &daemonTasks{idle: make(chan struct{}, 1), log: logger, accountID: record.UID}
	activity := &daemonActivity{tasks: tasks, record: record, host: localHostInfo()}
	if err = activity.history.load(record.Directory); err != nil {
		return err
	}
	if err = writeStateJSON(path, record); err != nil {
		return err
	}
	defer os.Remove(path)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if !standalone {
		if err = json.MarshalEncode(enc, daemonStartup{Daemon: record}); err != nil {
			return err
		}
		var ack string
		if err = json.UnmarshalDecode(dec, &ack); err != nil || ack != "ready" {
			return fmt.Errorf("daemon startup not committed")
		}
		os.Stdin.Close()
		os.Stdout.Close()
	} else {
		logutil.New(os.Stderr).Info("Daemon running.")
	}
	logger.Info("Daemon running.", "pid", record.ManagerPID)
	defer func() {
		if result != nil {
			logger.Error("Daemon stopped.", "error", result)
		} else {
			logger.Info("Daemon stopped.")
		}
	}()
	accountActivity.Store(activity)
	defer accountActivity.Store(nil)
	err = activity.serveDaemon(data, control, signals)
	return errors.Join(err, activity.history.save(record.Directory))
}

func (a *daemonActivity) serveDaemon(data, control net.Listener, signals <-chan os.Signal) error {
	const idleTimeout = 30 * time.Second
	var mu sync.Mutex
	streams := make(map[net.Conn]struct{})
	last := time.Now()
	stopped := make(chan struct{})
	stop := func(onlyIfIdle bool) {
		mu.Lock()
		if streams == nil || onlyIfIdle && (len(streams) > 0 || a.tasks.Busy() || time.Since(last) < idleTimeout) {
			mu.Unlock()
			return
		}
		active := streams
		streams = nil
		mu.Unlock()
		close(stopped)
		data.Close()
		control.Close()
		for conn := range active {
			conn.Close()
		}
	}

	var workers sync.WaitGroup
	var controlErr error
	rpc := a.controlServer(func() { stop(false) })
	workers.Go(func() {
		controlErr = rpc.Serve(control)
		stop(false)
	})
	workers.Go(func() {
		timeout := time.NewTimer(idleTimeout)
		defer timeout.Stop()
		for {
			select {
			case <-stopped:
				return
			case received := <-signals:
				if err := a.tasks.stopTasks(nil); err != nil {
					a.tasks.log.Error(fmt.Sprintf("Could not stop daemon after %s: %s", received, cleanText(err.Error())))
					continue
				}
				stop(false)
				return
			case <-a.tasks.idle:
				// Task completion never extends the grace period of the last stream.
				mu.Lock()
				if len(streams) == 0 {
					timeout.Reset(time.Until(last.Add(idleTimeout)))
				}
				mu.Unlock()
			case <-timeout.C:
				stop(true)
			}
		}
	})

	for {
		conn, err := data.Accept()
		if err != nil {
			stop(false)
			workers.Wait()
			_ = rpc.Stop()
			return errors.Join(listenerError(err), listenerError(controlErr))
		}
		mu.Lock()
		if streams == nil || len(streams) >= 256 {
			mu.Unlock()
			conn.Close()
			continue
		}
		streams[conn] = struct{}{}
		mu.Unlock()
		workers.Go(func() {
			a.serveData(conn)
			conn.Close()
			mu.Lock()
			delete(streams, conn)
			if len(streams) == 0 {
				last = time.Now()
				a.tasks.notifyIdle()
			}
			mu.Unlock()
		})
	}
}

func listenerError(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func daemonChildEnvironment(source []string, home string) []string {
	// All children share this daemon's application home, regardless of the
	// launcher's inherited environment casing or stale application-home value.
	env := make([]string, 0, len(source)+1)
	for _, item := range source {
		key, _, _ := strings.Cut(item, "=")
		if strings.EqualFold(key, "SSHO_HOME") || strings.EqualFold(key, "SSHORE_HOME") ||
			strings.EqualFold(key, "SSHO_STATE_DIR") || strings.EqualFold(key, "SSHORE_STATE_DIR") {
			continue
		}
		env = append(env, item)
	}
	return append(env, "SSHO_HOME="+home)
}

func launchLocalDaemonContext(ctx context.Context, executable ...string) (Daemon, error) {
	if err := ctx.Err(); err != nil {
		return Daemon{}, err
	}
	var empty Daemon
	request, err := newDaemon()
	if err != nil {
		return empty, err
	}
	exe, err := os.Executable()
	if err != nil {
		return empty, err
	}
	if len(executable) > 0 && executable[0] != "" {
		exe = executable[0]
	}
	cmd := exec.Command(exe, "daemon")
	sys.DetachAccountDaemon(cmd)
	dir, err := daemonDirectory()
	if err != nil {
		return empty, err
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return empty, err
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return empty, err
	}
	defer output.Close()
	if err = cmd.Start(); err != nil {
		return empty, err
	}
	committed := false
	defer func() {
		if committed {
			go cmd.Wait()
			return
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	startup, cancel := context.WithTimeoutCause(ctx, 10*time.Second, errors.New("local daemon startup timed out"))
	defer cancel()
	stopIO := context.AfterFunc(startup, func() { input.Close(); output.Close() })
	defer stopIO()
	pipeError := func(err error) error {
		if cause := context.Cause(startup); cause != nil {
			return cause
		}
		return err
	}
	enc := jsontext.NewEncoder(input)
	if err := json.MarshalEncode(enc, request); err != nil {
		return empty, pipeError(err)
	}
	var reply daemonStartup
	if err := json.UnmarshalDecode(jsontext.NewDecoder(output), &reply); err != nil {
		return empty, pipeError(fmt.Errorf("start local daemon: %w", err))
	}
	if reply.Error != "" {
		return empty, fmt.Errorf("start local daemon: %s", reply.Error)
	}
	r, err := readDaemon(filepath.Join(dir, "daemon.json"))
	if err != nil {
		return empty, err
	}
	if r != reply.Daemon || r.Token != request.Token || r.ProtocolVersion != protocolVersion {
		return empty, fmt.Errorf("local daemon changed during startup")
	}
	if cause := context.Cause(startup); cause != nil {
		return empty, cause
	}
	if err := json.MarshalEncode(enc, "ready"); err != nil {
		return empty, pipeError(err)
	}
	committed = true
	return r, nil
}

type leaseRequest struct {
	Peer *PeerTask `json:"peer,omitempty"`
}

// All live advertisements and leases belong to the account daemon. No state
// file or PID scan can recreate a lease after its connection has gone away.
type daemonActivity struct {
	history historyStore
	record  Daemon
	host    HostInfo
	tasks   *daemonTasks
}

var accountActivity atomic.Pointer[daemonActivity]

func openActivity(parent context.Context, r leaseRequest) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	record, err := ensureLocalDaemonContext(ctx)
	if err != nil {
		return nil, err
	}
	return dialDaemonStream(ctx, record.DaemonEndpoint, time.Now().Add(10*time.Second), dataLease, r)
}

func (s *daemonActivity) serve(c net.Conn, r leaseRequest, hosted bool) error {
	defer c.Close()
	if r.Peer != nil {
		if validateRemoteTask(*r.Peer) != nil {
			return fmt.Errorf("invalid origin resource record")
		}
		task, lease, err := s.tasks.registerPeer(*r.Peer, c)
		if err != nil {
			return err
		}
		defer s.tasks.finishPeerLease(task, lease)
	}
	heartbeat := hosted || r.Peer != nil
	if err := writeControlJSON(c, activityReady{Header: Header{Type: "activity_ready"}, Heartbeat: heartbeat}); err != nil {
		return err
	}
	_ = c.SetDeadline(time.Time{})
	// A local owner and its daemon sleep together. Elapsed time cannot
	// distinguish suspension from a dead client. The OS closes the socket
	// when the owner exits, even if the client cannot send a final message.
	for {
		var timeout *time.Timer
		if heartbeat {
			timeout = time.AfterFunc(heartbeatTimeout, func() { _ = c.Close() })
		}
		m, err := readMessage(c)
		if timeout != nil && !timeout.Stop() {
			return fmt.Errorf("heartbeat timed out")
		}
		if err != nil {
			return err
		}
		if !heartbeat || m.Type != "pulse" {
			return fmt.Errorf("unexpected activity message")
		}
	}
}

func sendLeaseMessage(c net.Conn, kind string) error {
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	defer c.SetWriteDeadline(time.Time{})
	return writeControlJSON(c, Header{Type: kind})
}

func leaseActivity(r leaseRequest) (func(), error) {
	c, err := openActivity(context.Background(), r)
	if err != nil {
		return nil, err
	}
	stop, _, err := acceptActivityLeaseControl(context.Background(), c, nil)
	return stop, err
}

func acceptActivityLeaseControl(ctx context.Context, c net.Conn, onStop func()) (func(), <-chan struct{}, error) {
	closeConnection := sync.OnceFunc(func() { _ = c.Close() })
	stop := context.AfterFunc(ctx, closeConnection)
	ready, err := receive[activityReady](c)
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err != nil:
		err = fmt.Errorf("activity registration failed: %w", err)
	case ready.Type != "activity_ready":
		err = fmt.Errorf("unexpected activity registration reply: %s", ready.Type)
	}
	if err != nil {
		stop()
		closeConnection()
		return nil, nil, err
	}
	_ = c.SetDeadline(time.Time{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer closeConnection()
		defer stop()
		if ready.Heartbeat {
			go pulseLease(c, finished, closeConnection)
		}
		_, _ = readMessage(c)
		if onStop != nil {
			onStop()
		}
	}()
	return sync.OnceFunc(func() { closeConnection(); <-finished }), finished, nil
}

func pulseLease(c net.Conn, finished <-chan struct{}, closeConnection func()) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-finished:
			return
		case <-ticker.C:
			if sendLeaseMessage(c, "pulse") != nil {
				closeConnection()
				return
			}
		}
	}
}

func validDaemonAddress(address string) bool {
	endpoint, err := netip.ParseAddrPort(address)
	return err == nil && endpoint.Addr() == netip.AddrFrom4([4]byte{127, 0, 0, 1}) && endpoint.Port() != 0
}

type daemonDataKind string

const (
	dataLaunch    daemonDataKind = "launch"
	dataLease     daemonDataKind = "lease"
	dataBreakaway daemonDataKind = "breakaway"
	dataTask      daemonDataKind = "task"
	dataNative    daemonDataKind = "native"
)

type daemonDataRequest struct {
	Token           string
	ProtocolVersion uint32
	Kind            daemonDataKind
	Input           jsontext.Value
}

func openDaemonData(ctx context.Context, stream net.Conn, endpoint DaemonEndpoint, kind daemonDataKind, input any) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	body, err := json.Marshal(input)
	if err == nil {
		err = writeControlJSONLimit(stream, daemonDataRequest{endpoint.Token, protocolVersion, kind, body}, daemonBodyLimit)
	}
	if err == nil {
		var problem string
		err = readControlJSON(stream, &problem)
		if err == nil && problem != "" {
			err = errors.New(problem)
		}
	}
	if err == nil && stop() {
		return stream, nil
	}
	_ = stream.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, err
}

func (activity *daemonActivity) serveData(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var req daemonDataRequest
	if readControlJSONLimit(c, &req, daemonBodyLimit) != nil {
		return
	}
	if err := activity.record.authorize(req.Token, req.ProtocolVersion); err != nil {
		_ = writeControlJSON(c, err.Error())
		return
	}
	run, err := daemonDataHandler(req, activity)
	if err != nil {
		_ = writeControlJSON(c, err.Error())
		return
	}
	if writeControlJSON(c, "") == nil {
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		run(c)
	}
}

func daemonDataHandler(req daemonDataRequest, activity *daemonActivity) (func(net.Conn), error) {
	switch req.Kind {
	case dataTask, dataNative:
		var id TaskID
		if err := json.Unmarshal(req.Input, &id); err != nil {
			return nil, err
		}
		task := activity.tasks.shell(id)
		if task == nil || req.Kind == dataNative && task.hosted {
			return nil, errors.New("task no longer exists")
		}
		return func(c net.Conn) { serveTaskCommand(c, task.serveTask) }, nil
	case dataLaunch:
		var input resourceConfig
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(input.Directory) {
			return nil, errors.New("invalid launch")
		}
		home, err := sshoHomePath()
		if err != nil {
			return nil, err
		}
		input.Env = daemonChildEnvironment(input.Env, home)
		return func(c net.Conn) { _ = c.SetDeadline(time.Time{}); _ = runDaemonResource(c, input, activity.tasks) }, nil
	case dataLease:
		var input leaseRequest
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		return func(c net.Conn) { activity.serve(c, input, false) }, nil
	case dataBreakaway:
		var input breakawayRequest
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		return func(c net.Conn) { serveBreakaway(c, input) }, nil
	default:
		return nil, errors.New("unknown daemon data operation")
	}
}

func init() { arpclog.SetLevel(arpclog.LevelNone) }

const daemonBodyLimit = 1 << 20
const daemonRequestTimeout = 40 * time.Second

type rpcEnvelope[Body any] struct {
	Token           string
	ProtocolVersion uint32
	Body            Body
}

func (record Daemon) authorize(token string, peerVersion uint32) error {
	if subtle.ConstantTimeCompare([]byte(token), []byte(record.Token)) != 1 {
		return errors.New("unauthorized")
	}
	return checkPeerProtocol(peerVersion, "daemon client")
}

func registerDaemonRPC[Request, Reply any](server *arpc.Server, record Daemon, method string, handle func(context.Context, Request) (Reply, error)) {
	registerDaemonRPCThen(server, record, method, handle, nil)
}

func registerDaemonRPCThen[Request, Reply any](server *arpc.Server, record Daemon, method string,
	handle func(context.Context, Request) (Reply, error), afterReply func()) {
	server.Handler.Handle(method, func(call *arpc.Context) {
		var request rpcEnvelope[Request]
		if err := call.Bind(&request); err != nil {
			_ = call.Error(err.Error())
			return
		}
		if err := record.authorize(request.Token, request.ProtocolVersion); err != nil {
			_ = call.Error(err.Error())
			return
		}
		reply, err := handle(call, request.Body)
		if err != nil {
			_ = call.Error(err.Error())
			return
		}
		if err := call.Write(reply); err == nil && afterReply != nil {
			afterReply()
		}
	})
}

func (activity *daemonActivity) controlServer(stop func()) *arpc.Server {
	record := activity.record
	server := arpc.NewServer()
	server.MaxLoad = 64
	server.Handler.SetMaxBodyLen(daemonBodyLimit)
	activity.history.register(server, record)
	registerDaemonRPC(server, record, "Shell.Confirm", func(_ context.Context, req routeConfirmation) (struct{}, error) {
		task := activity.tasks.shell(req.Instance)
		if task == nil {
			return struct{}{}, errSessionEnded
		}
		return struct{}{}, task.confirmShellRoute(req)
	})
	registerDaemonRPC(server, record, "Shell.Detach", func(_ context.Context, req pinRequest) (struct{}, error) {
		task := activity.tasks.shell(req.Instance)
		if task == nil {
			return struct{}{}, errSessionEnded
		}
		active, _, err := task.session.PinActive(req.TTL)
		if err == nil {
			err = writeAttachmentMessage(active, Header{Type: "detach_requested"})
		}
		return struct{}{}, err
	})
	registerDaemonRPC(server, record, "Shell.Targets", func(_ context.Context, q targetQuery) (targetReply, error) {
		task := activity.tasks.shell(q.Current)
		if task == nil {
			return targetReply{}, errSessionEnded
		}
		return task.sessionTargets(q)
	})
	registerDaemonRPC(server, record, "Shell.Console", func(_ context.Context, q consoleQuery) (string, error) {
		return consoleInventory(q), nil
	})
	registerDaemonRPC(server, record, "Task.Inventory", func(_ context.Context, prefix string) (inventory, error) {
		return activity.liveInventory(prefix, false), nil
	})
	registerDaemonRPC(server, record, "Task.Activity", func(_ context.Context, prefix string) (inventory, error) {
		return activity.liveInventory(prefix, true), nil
	})
	registerDaemonRPC(server, record, "Resource.ForHost", func(_ context.Context, host string) ([]TaskID, error) {
		return activity.tasks.resourcesForHost(host), nil
	})
	registerDaemonRPC(server, record, "Task.Stop", func(_ context.Context, ids []TaskID) ([]string, error) {
		return activity.tasks.stopTaskBatch(ids)
	})
	registerDaemonRPC(server, record, "Mount.Launch", func(_ context.Context, local string) (mountLaunch, error) {
		if !filepath.IsAbs(local) {
			return mountLaunch{}, fmt.Errorf("mount lookup requires an absolute path")
		}
		launch, err := activity.tasks.mountLaunch(local)
		if err == errNoRunningMount {
			return mountLaunch{}, nil
		}
		return launch, err
	})
	registerDaemonRPC(server, record, "Shell.Create", func(_ context.Context, req shellCreateRequest) (TaskID, error) {
		if !filepath.IsAbs(req.Directory) {
			return 0, fmt.Errorf("invalid shell creation")
		}
		if !req.Hosted {
			home, err := sshoHomePath()
			if err != nil {
				return 0, err
			}
			req.Env = daemonChildEnvironment(req.Env, home)
		}
		shell, err := activity.tasks.newShell(req)
		if err != nil {
			return 0, err
		}
		return shell.id(), nil
	})
	registerDaemonRPC(server, record, "Admin.Plan", func(_ context.Context, _ struct{}) (shutdownPlan, error) {
		return activity.tasks.shutdownPlan(record), nil
	})
	registerDaemonRPCThen(server, record, "Admin.Shutdown", func(_ context.Context, plan shutdownPlan) (struct{}, error) {
		return struct{}{}, activity.tasks.shutdown(record, plan)
	}, func() {
		// ARPC Call.Write can return before the client has read the reply.
		time.AfterFunc(100*time.Millisecond, stop)
	})
	return server
}

func callDaemon[Request, Reply any](ctx context.Context, endpoint DaemonEndpoint, method string, request Request, reply *Reply) error {
	if !validDaemonAddress(endpoint.ControlAddress) {
		return fmt.Errorf("invalid daemon control endpoint")
	}
	return callDaemonRPC(ctx, endpoint, func() (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", endpoint.ControlAddress)
	}, method, request, reply)
}

func callDaemonRPC[Request, Reply any](ctx context.Context, endpoint DaemonEndpoint, dial arpc.DialerFunc,
	method string, request Request, reply *Reply) error {
	client, err := newDaemonRPCClient(dial)
	if err != nil {
		return err
	}
	defer client.Stop()
	return callRPC(ctx, client, endpoint, method, request, reply)
}

func newDaemonRPCClient(dial arpc.DialerFunc) (*arpc.Client, error) {
	handler := arpc.NewHandler()
	handler.SetMaxBodyLen(daemonBodyLimit)
	handler.SetMaxReconnectTimes(1)
	var opened atomic.Bool
	return arpc.NewClient(func() (net.Conn, error) {
		if opened.Swap(true) {
			return nil, net.ErrClosed
		}
		return dial()
	}, handler)
}

func callRPC[Request, Reply any](ctx context.Context, client *arpc.Client, endpoint DaemonEndpoint, method string, request Request, reply *Reply) error {
	if err := checkPeerProtocol(endpoint.ProtocolVersion, "daemon"); err != nil {
		return err
	}
	wrapped := rpcEnvelope[Request]{Token: endpoint.Token, ProtocolVersion: protocolVersion, Body: request}
	return client.CallContext(ctx, method, wrapped, reply)
}

func callShellRPC[Request, Reply any](ctx context.Context, t *clientTransport, method string, request Request, reply *Reply) error {
	if t == nil || t.dialControl == nil {
		record, err := existingDaemon()
		if err != nil {
			return err
		}
		return callDaemon(ctx, record.DaemonEndpoint, method, request, reply)
	}
	return callDaemonRPC(ctx, t.endpoint, func() (net.Conn, error) { return t.dialControl(ctx) }, method, request, reply)
}

type peerDaemon struct {
	ssh    *sshio.Client
	rpc    *arpc.Client
	record Daemon
}

func openPeerDaemon(ctx context.Context, route accountRoute) (*peerDaemon, error) {
	client, err := dialAccount(ctx, withSSHDiagnostics(sshConnectionOptions(route), os.Stderr), os.Stderr)
	if err != nil {
		return nil, err
	}
	peer := &peerDaemon{ssh: client}
	peer.record, err = remoteDaemonEndpoint(ctx, client)
	if err == nil && peer.record.UID != "" {
		peer.rpc, err = newDaemonRPCClient(func() (net.Conn, error) {
			return client.DialTCP(ctx, peer.record.ControlAddress)
		})
	}
	if err != nil {
		peer.close()
		return nil, err
	}
	return peer, nil
}

func (peer *peerDaemon) close() {
	if peer.rpc != nil {
		peer.rpc.Stop()
	}
	peer.ssh.Close()
}

func callPeer[Reply any](ctx context.Context, peer *peerDaemon, method string, body any) (reply Reply, err error) {
	if peer.rpc == nil {
		return reply, errors.New("no remote daemon is running")
	}
	err = callRPC(ctx, peer.rpc, peer.record.DaemonEndpoint, method, body, &reply)
	return reply, err
}

func waitRemoteDaemonShutdown(ctx context.Context, client *sshio.Client, previous string) error {
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		current, err := remoteDaemonEndpoint(ctx, client)
		if err != nil {
			return fmt.Errorf("verify remote daemon shutdown: %w", err)
		}
		if current.UID == "" {
			return nil
		}
		if current.UID != previous {
			return errors.New("remote daemon changed during shutdown")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("remote daemon did not stop: %w", ctx.Err())
		case <-tick.C:
		}
	}
}
