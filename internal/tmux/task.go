package tmux

import (
	"cmp"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/term"
)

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

type TaskID = pty.TaskID

// Manager owns a daemon's live terminal sessions and their parent tree.
// Its zero value is ready to use.
type Manager struct {
	workers pty.Manager
	forest  forest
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
	pty.Launch
	SetupError error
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
	terminal     io.WriteCloser
	process      ProcessInfo
	pid          int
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
		PID: t.pid, Process: t.process, Active: t.active, Pinned: pinned, PinUntil: until,
		DetachedAt: t.detached, Attaching: t.pending != nil, Stopping: t.stoppingLocked()}
}

func (t *Session) WorkingDirectory() string {
	info := t.manager.workers.Inspect(t.id)
	t.guard.Lock()
	defer t.guard.Unlock()
	return cmp.Or(info.Directory, t.directory, t.config.Directory)
}

func (t *Session) ForegroundName() string {
	return t.manager.workers.Inspect(t.id).Foreground
}

func (t *Session) Done() <-chan struct{} { return t.node.done }

func (t *Session) startLocked(start Startup, size pty.Size, termName string) error {
	if t.config.SetupError != nil {
		return t.config.SetupError
	}
	l := t.config.Launch
	l.Cols, l.Rows = size.Cols, size.Rows
	l.Command = start.Argv
	l.Args = slices.Clone(l.Args)
	if start.NoLogin {
		l.Args = append(l.Args, "--no-login")
	}
	if start.NoProfile {
		l.Args = append(l.Args, "--no-profile")
	}
	l.Term = termName
	l.Output = sessionOutput{t}
	l.Started = func(info pty.ProcessInfo) {
		t.pid = info.PID
		t.process.Shell = info.Shell
		t.directory = info.Directory
	}
	input, err := t.manager.workers.Start(t.id, l)
	if err != nil {
		return err
	}
	t.stopTimer()
	t.terminal = input
	if len(start.Argv) > 0 {
		t.process.ProgramLine = strings.Join(start.Argv, " ")
	}
	go func() {
		code, err := t.manager.workers.Wait(t.id)
		// Even an immediately exiting child must follow the readiness reply.
		t.outputMu.Lock()
		t.outputMu.Unlock()
		t.terminalExited(code, err)
	}()
	return nil
}

type sessionOutput struct{ *Session }

func (t sessionOutput) Write(data []byte) (int, error) {
	t.outputMu.Lock()
	directory := t.reports.Observe(&t.modes, data)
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
	return len(data), nil
}

// AttachOptions supplies the requested terminal size and first-start options.
type AttachOptions struct {
	TreeKey, Term string
	Size          pty.Size
	Existing, Pin bool
	Startup       Startup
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
			_ = t.manager.workers.Redraw(t.id)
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
		if err := t.manager.workers.Resize(t.id, req.Size.Cols, req.Size.Rows); err != nil {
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
	released := t.releaseInputLocked(owner)
	if released {
		t.reapUnretainedLocked()
	}
	pinned, until := t.pinStateLocked()
	t.guard.Unlock()
	return Detachment{Released: released, Pinned: pinned, PinUntil: until}, nil
}

// Even after the process exits, an old input pump still needs to be stopped.
func (t *Session) releaseInputLocked(owner *Attachment) bool {
	active := t.active == owner
	if owner.input == nil || !active && !t.exited() {
		return false
	}
	input := owner.input
	input.Stop()
	owner.input = nil
	if !active {
		return false
	}
	t.manager.forest.releaseInput(input.claim)
	t.active = nil
	t.detached = time.Now()
	return true
}

func (t *Session) endLocked(state nodeState) (*Attachment, bool) {
	if !t.manager.forest.end(t.node, state) {
		return nil, false
	}
	old := t.active
	// Exit can precede the control loop's release. Revoke new writes now;
	// Detach will drain any frame already in flight.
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
		return t.manager.workers.Resize(t.id, size.Cols, size.Rows)
	}
	return nil
}

func (t *Session) Redraw(owner *Attachment) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.active == owner {
		_ = t.manager.workers.Redraw(t.id)
	}
}

// Inspect keeps a session state check and a short in-memory operation atomic.
// The operation must not block on I/O or call the session.
func (t *Session) Inspect(operation func(Snapshot) error) error {
	t.guard.Lock()
	defer t.guard.Unlock()
	return operation(t.snapshotLocked())
}
