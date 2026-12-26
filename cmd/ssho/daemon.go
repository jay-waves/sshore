package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/sys"
	"golang.org/x/term"
)

func daemonDirectory() (string, error) {
	dir, err := daemonLocation()
	if err != nil {
		return "", err
	}
	return prepareStateDir(filepath.Dir(dir), filepath.Base(dir))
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

func daemonPath() (string, error) {
	dir, err := daemonDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "daemon.json"), nil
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
	return ownedDaemon(dir, wait)
}

func ownedDaemon(dir string, wait time.Duration) (Daemon, error) {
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
	owner, err := daemonFileLock("owner")
	if err != nil {
		return err
	}
	defer owner.Close()
	// All local PTY workers inherit this scope. A pre-delegated daemon can
	// still run shells without a user bus, so let the worker check access.
	scopeErr := sys.DelegateDaemonScope()
	path, err := daemonPath()
	if err != nil {
		return err
	}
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
	err = serveDaemon(data, control, record, activity, signals)
	return errors.Join(err, activity.history.save(record.Directory))
}

func serveDaemon(data, control net.Listener, record Daemon, activity *daemonActivity, signals <-chan os.Signal) error {
	// The mutex protects bookkeeping only, never terminal I/O or worker startup.
	var mu sync.Mutex
	const idleTimeout = 30 * time.Second
	last := time.Now()
	stopping := false
	stopped := make(chan struct{})
	streams := make(map[net.Conn]struct{})
	var workers sync.WaitGroup
	stop := func(onlyIfIdle bool) bool {
		mu.Lock()
		if stopping || (onlyIfIdle && (len(streams) != 0 || activity.tasks.Busy() || time.Since(last) < idleTimeout)) {
			mu.Unlock()
			return false
		}
		stopping = true
		connections := streams
		streams = nil
		mu.Unlock()
		close(stopped)
		data.Close()
		control.Close()
		for c := range connections {
			c.Close()
		}
		return true
	}
	rpc := daemonControlServer(record, activity, func() { stop(false) })
	controlDone := make(chan error, 1)
	go func() {
		controlDone <- rpc.Serve(control)
		stop(false)
	}()
	done := make(chan struct{})
	monitorDone := make(chan struct{})
	defer func() { close(done); <-monitorDone }()
	go func() {
		defer close(monitorDone)
		// Once busy, wait for the last stream or task to leave. Task completion
		// must not extend the grace period measured from the last stream.
		timeout := time.After(idleTimeout)
		for {
			select {
			case <-done:
				return
			case received := <-signals:
				if err := activity.tasks.stopTasks(nil); err != nil {
					activity.tasks.log.Error(fmt.Sprintf("Could not stop daemon after %s: %s", received, cleanText(err.Error())))
					continue
				}
				stop(false)
				return
			case <-activity.tasks.idle:
				mu.Lock()
				if len(streams) == 0 && !activity.tasks.Busy() {
					timeout = time.After(time.Until(last.Add(idleTimeout)))
				}
				mu.Unlock()
			case <-timeout:
				timeout = nil
				if stop(true) {
					return
				}
			}
		}
	}()
	dataDone := make(chan error, 1)
	go func() {
		for {
			c, err := data.Accept()
			if err != nil {
				dataDone <- err
				stop(false)
				return
			}
			mu.Lock()
			if stopping || len(streams) >= 256 {
				mu.Unlock()
				c.Close()
				continue
			}
			streams[c] = struct{}{}
			workers.Add(1)
			mu.Unlock()
			go func() {
				defer func() {
					workers.Done()
					c.Close()
					mu.Lock()
					delete(streams, c)
					if len(streams) == 0 {
						last = time.Now()
						activity.tasks.notifyIdle()
					}
					mu.Unlock()
				}()
				serveDaemonData(c, record, activity)
			}()
		}
	}()
	<-stopped
	dataErr := <-dataDone
	if errors.Is(dataErr, net.ErrClosed) {
		dataErr = nil
	}
	controlErr := <-controlDone
	workers.Wait()
	_ = rpc.Stop()
	if errors.Is(controlErr, net.ErrClosed) {
		controlErr = nil
	}
	return errors.Join(dataErr, controlErr)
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
