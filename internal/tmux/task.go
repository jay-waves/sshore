package tmux

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/wsl"
)

// TaskID identifies a task within its owning account daemon.
type TaskID uint32

type TaskKind uint8

const (
	TaskInvalid TaskKind = iota
	TaskShell
	_ // Reserved for former run IDs.
	TaskMount
	TaskTunnel
)

func (id TaskID) Kind() TaskKind { return TaskKind(id & 0xf) }

func (kind TaskKind) String() string {
	switch kind {
	case TaskShell:
		return "shell"
	case TaskMount:
		return "mount"
	case TaskTunnel:
		return "tunnel"
	default:
		return "invalid"
	}
}

func (id TaskID) String() string {
	if id == 0 {
		return ""
	}
	return fmt.Sprintf("%08x", uint32(id))
}

var (
	ErrAttached    = errors.New("session already attached")
	ErrUnavailable = errors.New("session changed or is unavailable")
)

const (
	StateStarting = "starting"
	StateActive   = "active"
	StateWaiting  = "waiting"
	StateDetached = "detached"
	StateExited   = "exited"
)

// Manager owns a daemon's live terminal sessions and their parent tree.
// Its zero value is ready to use.
type Manager struct {
	forest forest
}

type SessionConfig struct {
	ID           TaskID
	Parent       *Session
	Process      ProcessConfig
	Logger       *slog.Logger
	StartTimeout time.Duration
	RetryStart   bool
	Events       Events
}

// ProcessConfig describes the host environment for a session's first attachment.
type ProcessConfig struct {
	Directory, FallbackShell, TaskCgroup string
	WSLDistribution                      string
	WSLVariables, WSLPathVariables       []string
	Environment                          []string
	SetupError                           error
	ReportDirectory                      bool
}

type ProcessOptions struct {
	ID, Directory, Home            string
	Environment                    []string
	TaskCgroup                     string
	Executable                     string
	SetupError                     error
	Hosted                         bool
	WSLDistribution                string
	WSLVariables, WSLPathVariables []string
}

func NewProcessConfig(options ProcessOptions) ProcessConfig {
	source := options.Environment
	if source == nil {
		source = os.Environ()
	}
	config := ProcessConfig{
		Directory: options.Directory, TaskCgroup: options.TaskCgroup,
		SetupError:      options.SetupError,
		WSLDistribution: options.WSLDistribution,
		WSLVariables:    options.WSLVariables, WSLPathVariables: options.WSLPathVariables,
		ReportDirectory: runtime.GOOS == "windows" && !options.Hosted,
	}
	if options.Hosted {
		config.Environment = HostedEnvironment(source, options.ID, options.Executable, options.Home)
		config.FallbackShell = "/bin/bash"
		return config
	}
	config.Environment = LocalEnvironment(source, options.ID, options.Home)
	return config
}

type Startup struct {
	Argv               []string
	NoLogin, NoProfile bool
}

func (s Startup) configured() bool {
	return len(s.Argv) != 0 || s.NoLogin || s.NoProfile
}

// Create registers a session. The first attachment starts its process.
func (m *Manager) Create(config SessionConfig) (*Session, error) {
	if config.Parent != nil && config.Parent.manager != m {
		return nil, errors.New("parent belongs to another session manager")
	}
	config.Process.Environment = slices.Clone(config.Process.Environment)
	node := &treeNode{id: rand.Text(), done: make(chan struct{})}
	session := &Session{events: config.Events, manager: m, id: config.ID, logger: config.Logger,
		config: config.Process, retryStart: config.RetryStart, node: node}
	node.session = session
	if parent := config.Parent; parent != nil {
		m.forest.setParent(session.node, parent.node)
	}
	if config.StartTimeout > 0 {
		session.expireUnstarted(config.StartTimeout)
	}
	if parent := config.Parent; parent != nil {
		session.watchParent(parent.node)
	}
	return session, nil
}

// Session owns a process, its terminal and the active attachment.
type Session struct {
	guard        sync.Mutex
	outputMu     sync.Mutex // Orders terminal output and replay.
	pending      *Attachment
	events       Events
	manager      *Manager
	id           TaskID
	logger       *slog.Logger
	node         *treeNode
	endpoints    map[string]*terminalEndpoint
	terminal     *pty.Terminal
	process      ProcessInfo
	config       ProcessConfig
	retryStart   bool
	detached     time.Time
	active       *Attachment
	stopReason   string
	modes        term.InputState
	reports      term.DirectoryReport
	directory    string
	pinUntil     *time.Time  // nil is unpinned, zero time is an indefinite pin.
	timer        *time.Timer // Startup expiry before Start, pin expiry after Start.
	scopeLost    bool
	ownerClaimed bool
}

// Key is immutable after registration.
func (t *Session) Key() string { return t.node.id }
func (t *Session) ID() TaskID  { return t.id }

func (t *Session) ownerIDLocked() TaskID {
	if parent := t.node.Parent(); parent != nil && !parent.Ended() {
		return parent.session.id
	}
	return 0
}

func (t *Session) Hold(key string) (func(), bool) {
	release, ok := t.manager.forest.hold(t.node, key)
	if !ok {
		return nil, false
	}
	return func() {
		release()
	}, true
}

func (t *Session) setTimer(after time.Duration, run func()) {
	t.stopTimer()
	if after != 0 {
		t.timer = time.AfterFunc(after, run)
	}
}

func (t *Session) stopTimer() {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}

type ProcessInfo struct{ Shell, ProgramLine string }

func (t *Session) startedLocked() bool  { return t.terminal != nil }
func (t *Session) exited() bool         { return t.node.Ended() }
func (t *Session) stoppingLocked() bool { return t.stopReason != "" }

func (t *Session) stateLocked() string {
	switch {
	case t.exited():
		return StateExited
	case t.active != nil:
		return StateActive
	case !t.startedLocked():
		return StateStarting
	case t.pending != nil || t.manager.forest.waiting(t.node):
		return StateWaiting
	default:
		return StateDetached
	}
}

type Snapshot struct {
	Key                  string
	ID, OwnerID          TaskID
	State, Directory     string
	PID                  int
	Process              ProcessInfo
	Active               *Attachment
	Pinned, Stopping     bool
	Attaching            bool
	PinUntil, DetachedAt time.Time
}

// Snapshot is a consistent view of a live session for publication or display.
func (t *Session) Snapshot() Snapshot {
	t.guard.Lock()
	defer t.guard.Unlock()
	return t.snapshotLocked()
}

func (t *Session) snapshotLocked() Snapshot {
	pinned, until := t.pinStateLocked()
	return Snapshot{Key: t.node.id, ID: t.id, OwnerID: t.ownerIDLocked(), State: t.stateLocked(), Directory: cmp.Or(t.directory, t.config.Directory),
		PID: t.pidLocked(), Process: t.process, Active: t.active, Pinned: pinned, PinUntil: until,
		DetachedAt: t.detached, Attaching: t.pending != nil, Stopping: t.stoppingLocked()}
}

func (t *Session) pidLocked() int {
	if t.terminal == nil {
		return 0
	}
	return t.terminal.PID()
}

// WorkingDirectory prefers the terminal's report, then the live process's
// directory and finally the configured startup directory.
func (t *Session) WorkingDirectory() string {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.directory != "" {
		return t.directory
	}
	if pid := t.pidLocked(); pid > 0 && !t.exited() {
		if directory, err := sys.WorkingDirectory(pid); err == nil && directory != "" {
			return directory
		}
	}
	return t.config.Directory
}

// ForegroundName keeps OS queries outside the session lock.
func (t *Session) ForegroundName() string {
	t.guard.Lock()
	terminal := t.terminal
	t.guard.Unlock()
	if terminal == nil {
		return ""
	}
	return terminal.ForegroundName()
}

func (t *Session) Done() <-chan struct{} { return t.node.done }

func (t *Session) pumpOutput(reportDirectory bool) {
	var buffer [8192]byte
	for {
		n, err := t.terminal.Read(buffer[:])
		if n > 0 {
			t.forwardOutput(buffer[:n], reportDirectory)
		}
		if err != nil {
			exit := t.terminal.Wait()
			// A program that exits immediately still gets its ready reply first.
			t.outputMu.Lock()
			t.outputMu.Unlock()
			t.terminalExited(exit)
			return
		}
	}
}

func (t *Session) forwardOutput(data []byte, reportDirectory bool) {
	t.outputMu.Lock()
	var directory string
	if reportDirectory {
		directory = t.reports.Observe(&t.modes, data)
	} else {
		t.modes.Observe(data)
	}
	t.guard.Lock()
	if directory != "" && directory != t.directory {
		t.directory = directory
	}
	owner := t.active
	t.guard.Unlock()
	if owner != nil {
		_ = owner.Output(data)
	}
	t.outputMu.Unlock()
}

// AttachOptions supplies the requested terminal size and first-start options.
type AttachOptions struct {
	TreeKey, Term string
	Size          pty.Size
	Existing, Pin bool
	Startup       Startup
}

func (t *Session) startLocked(startup Startup, size pty.Size, term string) error {
	config := t.config
	env := config.Environment
	if env == nil {
		env = os.Environ()
	}
	if config.SetupError != nil {
		return config.SetupError
	}
	env = append(append([]string(nil), env...), "TERM="+term)
	var process Process
	var err error
	if config.WSLDistribution != "" && runtime.GOOS == "windows" {
		env = wsl.WithEnvironment(env, config.WSLVariables, config.WSLPathVariables)
		var command string
		if len(startup.Argv) != 0 {
			var words []string
			for _, arg := range startup.Argv {
				words = append(words, QuotePOSIX(arg))
			}
			command = "sh -lc " + QuotePOSIX(strings.Join(words, " "))
		}
		var executable string
		executable, err = os.Executable()
		if err == nil {
			process = Process{Program: executable, Args: []string{"daemon", "wsl-worker", config.WSLDistribution, command}, Env: env, Dir: config.Directory}
		}
	} else {
		process, err = Build(env, config.FallbackShell, config.Directory, startup.Argv, startup.NoLogin, startup.NoProfile)
	}
	if err != nil {
		return err
	}
	terminal, err := pty.Start(pty.Config{
		Cmd: process.ExecCommand(context.Background()), Size: size, TaskCgroup: config.TaskCgroup,
	})
	if err != nil {
		return err
	}
	name := filepath.Base(process.Program)
	if runtime.GOOS == "windows" {
		name = strings.TrimSuffix(strings.ToLower(name), ".exe")
	}
	if config.WSLDistribution != "" {
		name = "wsl:" + config.WSLDistribution
	}
	t.stopTimer()
	t.terminal = terminal
	t.process = ProcessInfo{Shell: name, ProgramLine: FormatCommand(startup.Argv)}
	// The child inherits its settings. The live session only needs its process state.
	t.config = ProcessConfig{Directory: config.Directory}
	go t.pumpOutput(config.ReportDirectory)
	return nil
}

// Attach reserves the foreground, sends readiness, and starts exchanging bytes.
// The reservation survives while ready and replay write without the session lock.
// Stopping closes owner.Done(), which the caller can use to cancel ready.
// The caller closes the channel if Attach fails.
func (t *Session) Attach(owner *Attachment, req AttachOptions, ready func(string, Snapshot) error) error {
	t.guard.Lock()
	if err := t.checkAttachLocked(req); err != nil {
		t.guard.Unlock()
		return err
	}
	if t.pending != nil || t.active != nil {
		t.guard.Unlock()
		return ErrAttached
	}
	forest := &t.manager.forest
	r, err := forest.reserve(t.node, req.TreeKey, func() bool {
		t.reapUnretainedLocked()
		return !t.stoppingLocked()
	})
	if err != nil {
		t.guard.Unlock()
		return err
	}
	t.pending = owner
	t.guard.Unlock()

	t.outputMu.Lock()
	state, initial, err := t.prepareAttachment(req)
	if err == nil && ready != nil {
		err = ready(r.claim.key, state)
	}
	if err == nil {
		if data := t.modes.Replay(); len(data) > 0 {
			err = owner.Output(data)
		}
	}

	t.guard.Lock()
	if err == nil {
		err = t.checkAttachLocked(req)
	}
	if err == nil {
		select {
		case <-owner.Done():
			err = io.ErrClosedPipe
		default:
		}
	}
	if !forest.finishAttach(r, err == nil) && err == nil {
		err = ErrUnavailable
	}
	t.pending = nil
	if err == nil {
		owner.input = &inputLease{terminal: t.terminal, claim: r.claim}
		t.active = owner
		if r.adopted {
			t.scopeLost = false
			t.watchParent(r.parent)
		}
		t.startInput(owner)
		if !initial {
			pty.RequestRedraw(t.terminal)
		}
	}
	abort := err != nil && initial && !t.exited() && !t.stoppingLocked() &&
		(!t.retryStart || t.startedLocked())
	if abort {
		t.stopReason = "initial attachment failed"
		t.endLocked(nodeWithdrawn)
	}
	t.guard.Unlock()
	t.outputMu.Unlock()
	if err == nil && t.logger != nil {
		t.logger.Info("shell attached")
	}
	if abort {
		if t.retryStart {
			t.Close()
		} else {
			_ = t.stopTerminal()
		}
	}
	return err
}

func (t *Session) checkAttachLocked(req AttachOptions) error {
	if t.exited() {
		return ErrEnded
	}
	if t.stoppingLocked() || req.Existing && !t.startedLocked() {
		return ErrUnavailable
	}
	return nil
}

func (t *Session) prepareAttachment(req AttachOptions) (Snapshot, bool, error) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if err := t.checkAttachLocked(req); err != nil {
		return Snapshot{}, false, err
	}
	initial := !t.startedLocked()
	if initial {
		if err := t.startLocked(req.Startup, req.Size, req.Term); err != nil {
			return Snapshot{}, initial, err
		}
		if req.Pin {
			if err := t.pinLocked(0); err != nil {
				return Snapshot{}, initial, err
			}
		}
	} else {
		if req.Startup.configured() {
			return Snapshot{}, initial, errors.New("startup options require a new managed shell")
		}
		if err := t.terminal.Resize(req.Size); err != nil {
			return Snapshot{}, initial, err
		}
	}
	return t.snapshotLocked(), initial, nil
}

type Detachment struct {
	Released bool
	Pinned   bool
	PinUntil time.Time
}

type PinFailure struct{ error }

// Detach cancels the old input writer before publishing the new state.
// A non-nil retention duration pins the session as part of that same change.
func (t *Session) Detach(owner *Attachment, retention *time.Duration) (Detachment, error) {
	t.guard.Lock()
	if retention != nil {
		if t.active != owner {
			t.guard.Unlock()
			return Detachment{}, PinFailure{errors.New("shell has no active attachment")}
		}
		if err := t.pinLocked(*retention); err != nil {
			t.guard.Unlock()
			return Detachment{}, PinFailure{err}
		}
	}
	released, err := t.releaseInputLocked(owner)
	if released {
		t.reapUnretainedLocked()
	}
	pinned, until := t.pinStateLocked()
	t.guard.Unlock()
	if err != nil {
		t.Close()
	}
	return Detachment{Released: released, Pinned: pinned, PinUntil: until}, err
}

// Even after the process exits, an old input pump still needs to be stopped.
func (t *Session) releaseInputLocked(owner *Attachment) (bool, error) {
	active := t.active == owner
	if owner.input == nil || !active && !t.exited() {
		return false, nil
	}
	input := owner.input
	err := input.Stop()
	defer func() { owner.input = nil }()
	if !active {
		return false, nil
	}
	if err != nil {
		t.stopReason = "terminal input cancellation failed"
		t.endLocked(nodeWithdrawn)
		return false, err
	}
	t.manager.forest.releaseInput(input.claim)
	t.active = nil
	t.detached = time.Now()
	return true, nil
}

func (t *Session) endLocked(state nodeState) (*Attachment, bool) {
	if !t.manager.forest.end(t.node, state) {
		return nil, false
	}
	old := t.active
	// Exit can precede the control loop's release. Revoke new writes now;
	// Detach will interrupt and drain any write already in flight.
	if old != nil {
		old.input.stopped.Store(true)
	}
	t.active = nil
	t.stopTimer()
	return old, true
}

func (t *Session) ResizeAttached(owner *Attachment, size pty.Size) error {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.active == owner {
		return t.terminal.Resize(size)
	}
	return nil
}

func (t *Session) Redraw(owner *Attachment) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.active == owner {
		pty.RequestRedraw(t.terminal)
	}
}

// Inspect keeps a session state check and a short in-memory operation atomic.
// The operation must not block on I/O or call the session.
func (t *Session) Inspect(operation func(Snapshot) error) error {
	t.guard.Lock()
	defer t.guard.Unlock()
	return operation(t.snapshotLocked())
}
