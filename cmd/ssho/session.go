package main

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

	"github.com/jay-waves/sshore/internal/term"
)

var (
	errSessionAttached    = errors.New("session already attached")
	errSessionUnavailable = errors.New("session changed or is unavailable")
)

// Shell is the session state shared by the daemon, clients and history.
// SeenAt is zero for live shells. Route is learned by the observing client.
type Shell struct {
	Instance, Owner                    TaskID      `json:",omitzero"`
	Host                               string      `json:",omitzero"`
	HostInfo                           HostInfo    `json:",omitzero"`
	SourceHost                         string      `json:",omitzero"`
	Name, State                        string      `json:",omitzero"`
	PID                                int         `json:",omitzero"`
	Directory, ProgramLine, Foreground string      `json:",omitzero"`
	Hosted, Screen, Pinned, Stopping   bool        `json:",omitzero"`
	PinUntil, DetachedAt               time.Time   `json:",omitzero"`
	SeenAt                             time.Time   `json:",omitzero"`
	Route                              *Connection `json:",omitempty"`
}

// sessionManager owns a daemon's live terminal sessions and their parent tree.
// Its zero value is ready to use.
type sessionManager struct {
	mu     sync.Mutex
	tasks  map[TaskID]*ptyTerminal
	forest forest
}

type sessionConfig struct {
	ID           TaskID
	Parent       *terminalSession
	Process      ptyLaunch
	Logger       *slog.Logger
	StartTimeout time.Duration
	RetryStart   bool
	Events       sessionEvents
}

type sessionStartup struct {
	Argv               []string
	NoLogin, NoProfile bool
}

func (s sessionStartup) configured() bool {
	return len(s.Argv) != 0 || s.NoLogin || s.NoProfile
}

// Create registers a session. The first attachment starts its process.
func (m *sessionManager) Create(config sessionConfig) (*terminalSession, error) {
	if config.Parent != nil && config.Parent.manager != m {
		return nil, errors.New("parent belongs to another session manager")
	}
	config.Process.Environment = slices.Clone(config.Process.Environment)
	node := &treeNode{id: rand.Text(), done: make(chan struct{})}
	session := &terminalSession{events: config.Events, manager: m, id: config.ID, logger: config.Logger,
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

// terminalSession owns a process, its terminal and the active attachment.
type terminalSession struct {
	guard              sync.Mutex
	outputMu           sync.Mutex // Orders terminal output and replay.
	pending            *sessionAttachment
	events             sessionEvents
	manager            *sessionManager
	id                 TaskID
	logger             *slog.Logger
	node               *treeNode
	endpoints          map[string]*terminalEndpoint
	terminal           io.WriteCloser
	shell, programLine string
	pid                int
	config             ptyLaunch
	retryStart         bool
	detached           time.Time
	active             *sessionAttachment
	stopReason         string
	modes              term.InputState
	reports            term.DirectoryReport
	directory          string
	screen             bool
	pinUntil           *time.Time  // Detach deadline. Zero waits indefinitely for attach.
	timer              *time.Timer // sessionStartup expiry before Start, pin expiry after Start.
	scopeLost          bool
	ownerClaimed       bool
}

// Key is immutable after registration.
func (t *terminalSession) ownerIDLocked() TaskID {
	if parent := t.node.Parent(); parent != nil && !parent.Ended() {
		return parent.session.id
	}
	return 0
}

func (t *terminalSession) Hold(key string) (func(), bool) {
	release, ok := t.manager.forest.hold(t.node, key)
	if !ok {
		return nil, false
	}
	return func() {
		release()
	}, true
}

func (t *terminalSession) setTimer(after time.Duration, run func()) {
	t.stopTimer()
	if after != 0 {
		t.timer = time.AfterFunc(after, run)
	}
}

func (t *terminalSession) stopTimer() {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}

func (t *terminalSession) startedLocked() bool  { return t.terminal != nil }
func (t *terminalSession) exited() bool         { return t.node.Ended() }
func (t *terminalSession) stoppingLocked() bool { return t.stopReason != "" }

func (t *terminalSession) stateLocked() string {
	switch {
	case t.exited():
		return taskExited
	case t.active != nil:
		return taskActive
	case !t.startedLocked():
		return taskStarting
	case t.pending != nil || t.manager.forest.waiting(t.node):
		return taskWaiting
	default:
		return taskDetached
	}
}

func (t *terminalSession) Shell() Shell {
	t.guard.Lock()
	defer t.guard.Unlock()
	return t.shellLocked()
}

func (t *terminalSession) shellLocked() Shell {
	pinned, until := t.pinStateLocked()
	var source string
	if t.active != nil {
		source = t.active.sourceHost
	}
	return Shell{SourceHost: source, Instance: t.id, Owner: t.ownerIDLocked(), State: t.stateLocked(), Directory: cmp.Or(t.directory, t.config.Directory),
		PID: t.pid, Name: t.shell, ProgramLine: t.programLine, Screen: t.screen, Pinned: pinned, PinUntil: until,
		DetachedAt: t.detached, Stopping: t.stoppingLocked()}
}

func (t *terminalSession) WorkingDirectory() string {
	info := t.manager.inspectPTY(t.id)
	t.guard.Lock()
	defer t.guard.Unlock()
	return cmp.Or(info.Directory, t.directory, t.config.Directory)
}

func (t *terminalSession) ForegroundName() string {
	return t.manager.inspectPTY(t.id).Foreground
}

func (t *terminalSession) Done() <-chan struct{} { return t.node.done }

func (t *terminalSession) startLocked(start sessionStartup, size ptySize, termName string) error {
	if t.config.SetupError != nil {
		return t.config.SetupError
	}
	l := t.config
	l.Cols, l.Rows = size.Cols, size.Rows
	l.Command = start.Argv
	l.NoLogin, l.NoProfile = start.NoLogin, start.NoProfile
	l.Term = termName
	l.Output = sessionOutput{t}
	input, info, err := t.manager.startPTY(t.id, l)
	if err != nil {
		return err
	}
	t.pid, t.shell, t.directory = info.PID, info.Shell, info.Directory
	t.stopTimer()
	t.terminal = input
	if len(start.Argv) > 0 {
		t.programLine = strings.Join(start.Argv, " ")
	}
	go func() {
		code, err := t.manager.waitPTY(t.id)
		// Even an immediately exiting child must follow the readiness reply.
		t.outputMu.Lock()
		t.outputMu.Unlock()
		t.terminalExited(code, err)
	}()
	return nil
}

type sessionOutput struct{ *terminalSession }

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

// attachOptions supplies the requested terminal size and first-start options.
type attachOptions struct {
	TreeKey, Term string
	Size          ptySize
	Existing, Pin bool
	Startup       sessionStartup
}

// Attach reserves the foreground, sends readiness, and starts exchanging bytes.
// The reservation survives while ready and replay write without the session lock.
// Stopping closes owner.Done(), which the caller can use to cancel ready.
// The caller closes the channel if Attach fails.
func (t *terminalSession) Attach(owner *sessionAttachment, req attachOptions, ready func(string, Shell) error) error {
	t.guard.Lock()
	if err := t.checkAttachLocked(req); err != nil {
		t.guard.Unlock()
		return err
	}
	if t.pending != nil || t.active != nil {
		t.guard.Unlock()
		return errSessionAttached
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
		err = errSessionUnavailable
	}
	t.pending = nil
	if err == nil {
		owner.input = &inputLease{terminal: t.terminal, claim: r.claim}
		t.active = owner
		if t.pinUntil != nil {
			t.pinUntil = nil
			t.stopTimer()
		}
		if r.adopted {
			t.scopeLost = false
			t.watchParent(r.parent)
		}
		t.startInput(owner)
		if !initial {
			_ = t.manager.redrawPTY(t.id)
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
		t.logger.Info("Shell attached (" + attachmentDetail(state.Screen) + ")")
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

func (t *terminalSession) checkAttachLocked(req attachOptions) error {
	if t.exited() {
		return errSessionEnded
	}
	if t.stoppingLocked() || req.Existing && !t.startedLocked() {
		return errSessionUnavailable
	}
	return nil
}

func (t *terminalSession) prepareAttachment(req attachOptions) (Shell, bool, error) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if err := t.checkAttachLocked(req); err != nil {
		return Shell{}, false, err
	}
	initial := !t.startedLocked()
	if initial {
		if err := t.startLocked(req.Startup, req.Size, req.Term); err != nil {
			return Shell{}, initial, err
		}
		t.screen = req.Pin
	} else {
		if req.Startup.configured() {
			return Shell{}, initial, errors.New("startup options require a new managed shell")
		}
		if err := t.manager.resizePTY(t.id, req.Size.Cols, req.Size.Rows); err != nil {
			return Shell{}, initial, err
		}
	}
	state := t.shellLocked()
	// Advertise the post-attach policy, but keep retention until the handoff succeeds.
	state.Pinned, state.PinUntil = t.screen, time.Time{}
	return state, initial, nil
}

type detachment struct {
	Released bool
	Screen   bool
	Pinned   bool
	PinUntil time.Time
}

type pinFailure struct{ error }

// Detach cancels the old input writer before publishing the new state.
// A non-nil retention duration pins the session as part of that same change.
func (t *terminalSession) Detach(owner *sessionAttachment, retention *time.Duration) (detachment, error) {
	t.guard.Lock()
	if retention != nil {
		if t.active != owner {
			t.guard.Unlock()
			return detachment{}, pinFailure{errors.New("shell has no active attachment")}
		}
		if err := t.pinLocked(*retention); err != nil {
			t.guard.Unlock()
			return detachment{}, pinFailure{err}
		}
	}
	released := t.releaseInputLocked(owner)
	if released {
		t.reapUnretainedLocked()
	}
	pinned, until := t.pinStateLocked()
	result := detachment{Released: released, Screen: t.screen, Pinned: pinned, PinUntil: until}
	t.guard.Unlock()
	return result, nil
}

// Even after the process exits, an old input pump still needs to be stopped.
func (t *terminalSession) releaseInputLocked(owner *sessionAttachment) bool {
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

func (t *terminalSession) endLocked(state nodeState) (*sessionAttachment, bool) {
	if !t.manager.forest.end(t.node, state) {
		return nil, false
	}
	old := t.active
	// sessionExit can precede the control loop's release. Revoke new writes now;
	// Detach will drain any frame already in flight.
	if old != nil {
		old.input.stopped.Store(true)
	}
	t.active = nil
	t.stopTimer()
	return old, true
}

func (t *terminalSession) ResizeAttached(owner *sessionAttachment, size ptySize) error {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.active == owner {
		return t.manager.resizePTY(t.id, size.Cols, size.Rows)
	}
	return nil
}

func (t *terminalSession) Redraw(owner *sessionAttachment) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.active == owner {
		_ = t.manager.redrawPTY(t.id)
	}
}

// Inspect keeps a session state check and a short in-memory operation atomic.
// The operation must not block on I/O or call the session.
func (t *terminalSession) attachment() *sessionAttachment {
	t.guard.Lock()
	defer t.guard.Unlock()
	return t.active
}

func (t *terminalSession) inspectAttachment(operation func(*sessionAttachment) error) error {
	t.guard.Lock()
	defer t.guard.Unlock()
	return operation(t.active)
}
