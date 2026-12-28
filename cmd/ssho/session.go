package main

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// Create registers a session. The first attachment starts its process.
func (m *sessionManager) Create(config sessionConfig) (*terminalSession, error) {
	if config.Parent != nil && config.Parent.manager != m {
		return nil, errors.New("parent belongs to another session manager")
	}
	config.Process.Environment = slices.Clone(config.Process.Environment)
	session := &terminalSession{
		manager: m, events: config.Events, logger: config.Logger, done: make(chan struct{}),
		config: config.Process, retryStart: config.RetryStart,
		shell: Shell{Instance: config.ID, Directory: config.Process.Directory},
	}
	session.guard.Lock()
	if config.StartTimeout > 0 {
		session.setTimer(config.StartTimeout, session.CloseUnstarted)
	}
	if parent := config.Parent; parent != nil {
		m.forest.setParent(session, parent)
		session.watchParent(parent)
	}
	session.guard.Unlock()
	return session, nil
}

// terminalSession owns a process, its terminal and the active attachment.
type terminalSession struct {
	guard        sync.Mutex
	outputMu     sync.Mutex // Orders terminal output and replay.
	pending      *sessionAttachment
	events       sessionEvents
	manager      *sessionManager
	shell        Shell // Instance is immutable. Other fields are guarded by guard.
	logger       *slog.Logger
	done         chan struct{}
	parent       atomic.Pointer[terminalSession]
	children     map[*terminalSession]struct{} // Protected by the forest lock.
	state        atomic.Uint32
	endpoints    map[string]*terminalEndpoint
	terminal     io.WriteCloser
	config       ptyLaunch
	retryStart   bool
	active       *sessionAttachment
	stopReason   string
	modes        term.InputState
	reports      term.DirectoryReport
	timer        *time.Timer // Unstarted-session expiry before Start, pin expiry after Start.
	scopeLost    bool
	ownerClaimed bool
}

func (t *terminalSession) Hold(key string) (func(), bool) {
	return t.manager.forest.hold(t, key)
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
func (t *terminalSession) stoppingLocked() bool { return t.stopReason != "" }

func (t *terminalSession) stateLocked() string {
	switch {
	case t.exited():
		return taskExited
	case t.active != nil:
		return taskActive
	case !t.startedLocked():
		return taskStarting
	case t.pending != nil || t.manager.forest.waiting(t):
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
	s := t.shell
	s.State, s.Stopping = t.stateLocked(), t.stoppingLocked()
	if parent := liveParent(t); parent != nil {
		s.Owner = parent.shell.Instance
	}
	if t.active != nil {
		s.SourceHost = t.active.sourceHost
	}
	return s
}

func (t *terminalSession) WorkingDirectory() string {
	info := t.manager.inspectPTY(t.shell.Instance)
	t.guard.Lock()
	defer t.guard.Unlock()
	return cmp.Or(info.Directory, t.shell.Directory)
}

func (t *terminalSession) ForegroundName() string {
	return t.manager.inspectPTY(t.shell.Instance).Foreground
}

func (t *terminalSession) Done() <-chan struct{} { return t.done }

func (t *terminalSession) startLocked(start attachOptions) error {
	if t.config.SetupError != nil {
		return t.config.SetupError
	}
	l := t.config
	l.Cols, l.Rows = start.Size.Cols, start.Size.Rows
	l.Command = start.Argv
	l.NoLogin, l.NoProfile = start.NoLogin, start.NoProfile
	l.Term = start.Term
	l.Output = t
	input, info, err := t.manager.startPTY(t.shell.Instance, l)
	if err != nil {
		return err
	}
	t.shell.PID, t.shell.Name = info.PID, info.Shell
	t.shell.Directory = cmp.Or(info.Directory, t.shell.Directory)
	t.config = ptyLaunch{} // A running PTY no longer needs the startup environment.
	t.shell.ProgramLine = strings.Join(start.Argv, " ")
	t.shell.Screen, t.shell.Pinned = start.Pin, start.Pin
	t.stopTimer()
	t.terminal = input
	go func() {
		code, err := t.manager.waitPTY(t.shell.Instance)
		// Even an immediately exiting child must follow the readiness reply.
		t.outputMu.Lock()
		t.outputMu.Unlock()
		t.finish(false, &sessionExit{Code: code, Err: err})
	}()
	return nil
}

func (t *terminalSession) Write(data []byte) (int, error) {
	t.outputMu.Lock()
	directory := t.reports.Observe(&t.modes, data)
	t.guard.Lock()
	if directory != "" {
		t.shell.Directory = directory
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
	TreeKey, Term      string
	Size               ptySize
	Existing, Pin      bool
	NoLogin, NoProfile bool
	Argv               []string
}

func (o attachOptions) hasStartup() bool { return len(o.Argv) != 0 || o.NoLogin || o.NoProfile }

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
	r, err := forest.reserve(t, req.TreeKey)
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
		t.shell.Pinned, t.shell.PinUntil = t.shell.Screen, time.Time{}
		t.stopTimer()
		if r.adopted {
			t.scopeLost = false
			t.watchParent(r.parent)
		}
		t.startInput(owner)
		if !initial {
			_ = t.manager.redrawPTY(t.shell.Instance)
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
		if err := t.startLocked(req); err != nil {
			return Shell{}, initial, err
		}
	} else {
		if req.hasStartup() {
			return Shell{}, initial, errors.New("startup options require a new managed shell")
		}
		if err := t.manager.resizePTY(t.shell.Instance, req.Size.Cols, req.Size.Rows); err != nil {
			return Shell{}, initial, err
		}
	}
	state := t.shellLocked()
	// Advertise the post-attach policy, but keep retention until the handoff succeeds.
	state.Pinned, state.PinUntil = state.Screen, time.Time{}
	return state, initial, nil
}

// Detach pins and releases the terminal under the same lock.
// A nil result means another path already released input.
func (t *terminalSession) Detach(owner *sessionAttachment, retention *time.Duration) (*Shell, error) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if retention != nil {
		if t.active != owner {
			return nil, errors.New("shell has no active attachment")
		}
		if err := t.pinLocked(*retention); err != nil {
			return nil, err
		}
	}
	if !t.releaseInputLocked(owner) {
		return nil, nil
	}
	state := t.shellLocked()
	return &state, nil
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
	t.shell.DetachedAt = time.Now()
	t.reapUnretainedLocked()
	return true
}

func (t *terminalSession) endLocked(state nodeState) (*sessionAttachment, bool) {
	if !t.manager.forest.end(t, state) {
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
		return t.manager.resizePTY(t.shell.Instance, size.Cols, size.Rows)
	}
	return nil
}

func (t *terminalSession) Redraw(owner *sessionAttachment) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.active == owner {
		_ = t.manager.redrawPTY(t.shell.Instance)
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

// sessionEvents connects terminal transitions to the application. These callbacks are
// called with the task guard released. sessionExit runs before streams are closed.
type sessionEvents struct {
	Exit   func(*sessionAttachment, sessionExit)
	Closed func()
}

type sessionExit struct {
	Code   int
	Err    error
	Reason string
}

func (t *terminalSession) CloseUnstarted() { t.finish(true, nil) }
func (t *terminalSession) Close()          { t.finish(false, nil) }

// Only the caller that withdraws the session publishes its completion.
func (t *terminalSession) finish(unstartedOnly bool, exit *sessionExit) {
	t.guard.Lock()
	if unstartedOnly && t.startedLocked() {
		t.guard.Unlock()
		return
	}
	owner, ok := t.endLocked(nodeClosing)
	pending, reason := t.pending, t.stopReason
	t.guard.Unlock()
	if !ok {
		return
	}
	if exit != nil && t.events.Exit != nil {
		exit.Reason = reason
		t.events.Exit(owner, *exit)
	}
	if pending != nil {
		pending.Close()
	}
	if owner != nil {
		owner.Close()
	}
	if t.terminal != nil {
		_ = t.manager.closePTY(t.shell.Instance)
	}
	t.manager.forest.setParent(t, nil)
	if t.events.Closed != nil {
		t.events.Closed()
	}
	close(t.done)
}

// Stop requests process termination and waits for the terminal to close.
func (t *terminalSession) Stop(reason string) error {
	t.guard.Lock()
	if t.exited() || t.stoppingLocked() {
		t.guard.Unlock()
		return t.waitForClose(5*time.Second, "shell has not finished stopping")
	}
	t.stopReason = cmp.Or(reason, "shell stop requested")
	t.guard.Unlock()
	return t.stopTerminal()
}

func (t *terminalSession) stopTerminal() error {
	t.guard.Lock()
	pending, terminal := t.pending, t.terminal
	t.guard.Unlock()
	if pending != nil {
		pending.Close()
	}
	if terminal == nil {
		t.Close()
		return nil
	}
	if err := t.manager.cancelPTY(t.shell.Instance); err != nil {
		t.guard.Lock()
		if !t.exited() {
			t.stopReason = ""
		}
		t.guard.Unlock()
		return err
	}
	return t.waitForClose(10*time.Second, "shell process ended, but terminal cleanup timed out")
}

func (t *terminalSession) waitForClose(timeout time.Duration, detail string) error {
	select {
	case <-t.done:
		return nil
	case <-time.After(timeout):
		return errors.New(detail)
	}
}

// RetainedChildren lists live, pinned direct children. The sessionExit callback can
// read this list before the children become independent roots.
func (t *terminalSession) RetainedChildren() []Shell {
	var retained []Shell
	now := time.Now()
	for _, child := range t.manager.forest.children(t) {
		child.guard.Lock()
		if child.Parent() == t && !child.exited() && !child.stoppingLocked() && child.pinnedAt(now) {
			retained = append(retained, Shell{Instance: child.shell.Instance, Screen: child.shell.Screen, PinUntil: child.shell.PinUntil})
		}
		child.guard.Unlock()
	}
	slices.SortFunc(retained, func(a, b Shell) int { return cmp.Compare(a.Instance, b.Instance) })
	return retained[:min(len(retained), 64)]
}

func (t *terminalSession) pinnedAt(now time.Time) bool {
	return t.shell.Pinned && (t.shell.PinUntil.IsZero() || now.Before(t.shell.PinUntil))
}

// PinActive records retention without releasing the terminal.
func (t *terminalSession) PinActive(ttl time.Duration) (*sessionAttachment, time.Time, error) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.active == nil {
		return nil, time.Time{}, errors.New("shell has no active attachment")
	}
	err := t.pinLocked(ttl)
	return t.active, t.shell.PinUntil, err
}

func (t *terminalSession) pinLocked(ttl time.Duration) error {
	if ttl < 0 {
		return errors.New("invalid pin duration")
	}
	if t.exited() || t.stoppingLocked() || !t.startedLocked() {
		return errors.New("shell is ending or has not started")
	}
	if t.shell.Screen {
		return nil
	}
	var deadline time.Time
	if ttl != 0 {
		deadline = time.Now().Add(ttl)
	}
	t.shell.Pinned, t.shell.PinUntil = true, deadline
	t.setTimer(ttl, func() {
		t.guard.Lock()
		t.reapUnretainedLocked()
		t.guard.Unlock()
	})
	return nil
}

// unretained reports when the owner has gone and no pin keeps the task alive.
// An active attachment can finish even if its last pin has expired.
func (t *terminalSession) unretained(now time.Time) bool {
	if parent := t.Parent(); parent != nil && parent.exited() {
		t.scopeLost = true
	}
	if t.pinnedAt(now) {
		return false
	}
	if t.shell.Pinned {
		if t.scopeLost && t.active != nil {
			return false
		}
		t.shell.Pinned, t.shell.PinUntil = false, time.Time{}
		t.stopTimer()
	}
	return t.scopeLost
}

func (t *terminalSession) reapUnretainedLocked() {
	if t.exited() || t.stoppingLocked() || !t.unretained(time.Now()) {
		return
	}
	t.stopReason = "shell lifetime ended"
	go func() {
		if err := t.stopTerminal(); err != nil && t.logger != nil {
			t.logger.Error("could not stop shell after its retention ended", "error", err)
		}
	}()
}

func (t *terminalSession) watchParent(parent *terminalSession) {
	go func() {
		select {
		case <-parent.done:
			live, stopping := t.endScope(parent)
			if live && t.logger != nil {
				t.logger.Info("parent shell ended", "stopping", stopping)
			}
		case <-t.done:
		}
	}()
}

// ClaimOwner binds an authenticated owner's lifetime to this session. The
// caller validates the owner and signals OwnerEnded when its lease ends.
func (t *terminalSession) ClaimOwner() bool {
	t.guard.Lock()
	defer t.guard.Unlock()
	if t.ownerClaimed || t.exited() || t.stoppingLocked() {
		return false
	}
	t.ownerClaimed = true
	return true
}

// OwnerEnded revokes the route and applies the session's retention policy.
func (t *terminalSession) OwnerEnded() (live, stopping bool) {
	return t.endScope(nil)
}

func (t *terminalSession) endScope(parent *terminalSession) (live, stopping bool) {
	t.guard.Lock()
	defer t.guard.Unlock()
	if parent != nil {
		if t.Parent() != parent {
			return false, false
		}
		t.manager.forest.setParent(t, nil)
	}
	live = !t.exited() && !t.stoppingLocked()
	t.scopeLost = true
	t.reapUnretainedLocked()
	return live, t.stoppingLocked()
}

func attachmentDetail(screen bool) string {
	if screen {
		return "screen survives disconnects"
	}
	return "shell ends on disconnect"
}

func retentionDetail(screen bool, until time.Time) string {
	if screen {
		return "persistent screen"
	}
	if until.IsZero() {
		return "kept until next attach"
	}
	return "kept until next attach or " + until.Local().Format(time.RFC3339)
}

var errSessionEnded = errors.New("session is exiting")
var errSessionParentRequired = errors.New("enter this shell from its parent")

type nodeState uint32

const (
	nodeLive nodeState = iota
	nodeWithdrawn
	nodeClosing
)

func (n *terminalSession) Parent() *terminalSession { return n.parent.Load() }
func (n *terminalSession) exited() bool             { return nodeState(n.state.Load()) != nodeLive }

// A forest serializes changes to parent edges and reservations. The caller
// serializes the lifetime of each node with its own task lock.
type forest struct {
	mu     sync.Mutex
	claims map[string]*reservation
}

type reservationState uint8

const (
	reservationInput reservationState = iota
	reservationHeld
	reservationInputHeld
)

type reservation struct {
	node  *terminalSession
	key   string
	state reservationState
}

func (f *forest) setParent(node, parent *terminalSession) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setParentLocked(node, parent)
}

func (f *forest) setParentLocked(node, parent *terminalSession) {
	if old := node.Parent(); old != nil {
		delete(old.children, node)
	}
	if parent != nil {
		if parent.children == nil {
			parent.children = make(map[*terminalSession]struct{})
		}
		parent.children[node] = struct{}{}
	}
	node.parent.Store(parent)
}

func (f *forest) children(node *terminalSession) []*terminalSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Keys(node.children))
}

func liveParent(node *terminalSession) *terminalSession {
	if parent := node.Parent(); parent != nil && !parent.exited() {
		return parent
	}
	return nil
}

func root(node *terminalSession) *terminalSession {
	for parent := liveParent(node); parent != nil; parent = liveParent(node) {
		node = parent
	}
	return node
}

func onPath(node, ancestor *terminalSession) bool {
	for ; node != nil; node = liveParent(node) {
		if node == ancestor {
			return true
		}
	}
	return false
}

type attachmentReservation struct {
	claim, source     *reservation
	parent, oldParent *terminalSession
	adopted           bool
}

// finishAttach commits the reservation or gives the tree back to its previous owner.
func (f *forest) finishAttach(r *attachmentReservation, commit bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !commit || liveParent(r.claim.node) != r.parent {
		if node := r.claim.node; r.adopted && node.Parent() == r.parent {
			f.setParentLocked(node, r.oldParent)
		}
		delete(f.claims, r.claim.key)
		return false
	}
	if source := r.source; !r.adopted && source != nil && source.node == r.claim.node && f.claims[source.key] == source {
		delete(f.claims, source.key)
	}
	return true
}

// The session guard is held. Check retention and parentage under the same forest lock.
func (f *forest) reserve(node *terminalSession, key string) (*attachmentReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	node.reapUnretainedLocked()
	if node.stoppingLocked() || node.exited() {
		return nil, errSessionEnded
	}
	parent := liveParent(node)
	var source *reservation
	var sourceNode, sourceRoot *terminalSession
	if key != "" {
		source = f.claims[key]
		if source == nil || source.state != reservationHeld {
			return nil, errors.New("parent terminal reservation expired or is in use")
		}
		sourceNode = source.node
		sourceRoot = root(sourceNode)
		if sourceNode != node && onPath(sourceNode, node) {
			return nil, errors.New("target is an ancestor of the current shell")
		}
	}
	if sourceNode != node && parent != nil && parent != sourceNode {
		return nil, fmt.Errorf("%w %s", errSessionParentRequired, parent.shell.Instance)
	}
	adopt := sourceNode != nil && sourceNode != node && parent == nil
	targetRoot := root(node)
	for _, claim := range f.claims {
		if sourceNode != nil && claim.state == reservationHeld && onPath(sourceNode, claim.node) {
			continue
		}
		if r := root(claim.node); r == targetRoot || r == sourceRoot {
			return nil, fmt.Errorf("shell tree is in use at %s", claim.node.shell.Instance)
		}
	}
	claim := &reservation{node: node, key: rand.Text(), state: reservationInput}
	if f.claims == nil {
		f.claims = make(map[string]*reservation)
	}
	f.claims[claim.key] = claim
	r := &attachmentReservation{claim: claim, source: source, parent: parent, oldParent: node.Parent(), adopted: adopt}
	if adopt {
		f.setParentLocked(node, sourceNode)
		r.parent = sourceNode
	}
	return r, nil
}

func (f *forest) waiting(node *terminalSession) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, claim := range f.claims {
		if claim.node == node && claim.state != reservationInput || claim.node != node && onPath(claim.node, node) {
			return true
		}
	}
	return false
}

func (f *forest) end(node *terminalSession, next nodeState) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	previous := nodeState(node.state.Load())
	if next <= previous || next > nodeClosing {
		return false
	}
	if previous == nodeLive {
		maps.DeleteFunc(f.claims, func(_ string, claim *reservation) bool { return claim.node == node })
	}
	node.state.Store(uint32(next))
	return true
}

func (f *forest) releaseInput(claim *reservation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if claim.state == reservationInputHeld {
		claim.state = reservationHeld
	} else {
		delete(f.claims, claim.key)
	}
}

// hold retains the reservation after the input connection closes. The returned
// function releases it when the authenticated hold connection closes.
func (f *forest) hold(node *terminalSession, key string) (release func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	claim := f.claims[key]
	if claim == nil || claim.node != node || claim.state != reservationInput {
		return nil, false
	}
	claim.state = reservationInputHeld
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if claim.state == reservationInputHeld {
			claim.state = reservationInput
		} else {
			delete(f.claims, key)
		}
	}, true
}
