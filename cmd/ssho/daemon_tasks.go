package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/sys"
)

// The account daemon reviews shells and resources together for shutdown.
type daemonTask interface {
	stopTask() error
}

var errDaemonDraining = errors.New("daemon is shutting down")

type daemonTasks struct {
	log       *slog.Logger
	sessions  sessionManager
	draining  bool
	mu        sync.Mutex
	idle      chan struct{}
	entries   map[TaskID]daemonTask
	accountID string
}

func (s *daemonTasks) newShell(req shellCreateRequest) (*shellTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.admitLocked(TaskShell, 0)
	if err != nil {
		return nil, err
	}
	var terminalParent *terminalSession
	if parent, ok := s.entries[req.Parent].(*shellTask); ok {
		terminalParent = parent.session
	}
	task := &shellTask{
		registry: s, hosted: req.Hosted, environment: req.Env,
	}
	var logger *slog.Logger
	if s.log != nil {
		logger = logutil.WithID(s.log, id.String())
	}
	startTimeout := 15 * time.Second
	if req.Hosted {
		startTimeout = 30 * time.Second
	}
	task.session, err = s.sessions.Create(sessionConfig{
		ID: id, Parent: terminalParent, Process: task.processConfig(req.Directory),
		Logger:       logger,
		StartTimeout: startTimeout, RetryStart: req.Hosted,
		Events: sessionEvents{
			Exit: task.reportTerminalExit,
			Closed: func() {
				s.mu.Lock()
				s.removeLocked(id)
				s.mu.Unlock()
			},
		},
	})
	if err != nil {
		return nil, err
	}
	s.insertLocked(id, task)
	return task, nil
}

func (s *daemonTasks) shell(id TaskID) *shellTask {
	task, _ := s.lookupNumber(id).(*shellTask)
	return task
}

func (s *daemonTasks) nextTaskNumberLocked(kind TaskKind) TaskID {
	for {
		if uid := newTaskNumber(kind); s.entries[uid] == nil {
			return uid
		}
	}
}

func (s *daemonTasks) insertLocked(id TaskID, task daemonTask) {
	if s.entries == nil {
		s.entries = make(map[TaskID]daemonTask)
	}
	s.entries[id] = task
}

// The account keeps one namespace and one admission lock for shells and resources.
func (s *daemonTasks) admitLocked(kind TaskKind, id TaskID) (TaskID, error) {
	if s.draining {
		return 0, errDaemonDraining
	}
	if kind == TaskInvalid || id != 0 && id.Kind() != kind {
		return 0, fmt.Errorf("invalid task ID")
	}
	if id == 0 {
		return s.nextTaskNumberLocked(kind), nil
	}
	if s.entries[id] != nil {
		return 0, fmt.Errorf("task already exists")
	}
	return id, nil
}

func (s *daemonTasks) lookupNumber(id TaskID) daemonTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[id]
}

func (s *daemonTasks) resourceTasks() []*daemonResourceTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*daemonResourceTask
	for _, task := range s.entries {
		if resource, ok := task.(*daemonResourceTask); ok && resource.peerUID == 0 {
			result = append(result, resource)
		}
	}
	return result
}

func (s *daemonTasks) prepareHostMount(id TaskID, hostname, address, root string, windowsPaths bool) error {
	s.mu.Lock()
	descendants, err := s.prepareHostMountLocked(id, hostname, address, root, windowsPaths)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for _, task := range descendants {
		task.mu.Lock()
		remote := task.record.Remote
		task.mu.Unlock()
		if err := task.stopTask(); err != nil {
			return fmt.Errorf("cannot replace nested mount %s: %w", remote, err)
		}
	}
	return nil
}

func (s *daemonTasks) prepareHostMountLocked(id TaskID, hostname, address, root string, windowsPaths bool) ([]*daemonResourceTask, error) {
	var descendants []*daemonResourceTask
	current, ok := s.entries[id].(*daemonResourceTask)
	if !ok || current.peerUID != 0 {
		return nil, fmt.Errorf("mount task %s no longer exists", id)
	}
	for _, entry := range s.entries {
		task, ok := entry.(*daemonResourceTask)
		if !ok || task == current || task.peerUID != 0 {
			continue
		}
		task.mu.Lock()
		record := task.record
		task.mu.Unlock()
		if record.Kind != "mount" || !strings.EqualFold(record.PeerHostname, hostname) {
			continue
		}
		if record.HostIP != "" && address != "" && record.HostIP != address {
			return nil, fmt.Errorf("hostname %s is already used by another remote host", hostname)
		}
		if record.WindowsPaths != windowsPaths {
			return nil, fmt.Errorf("hostname %s reported inconsistent path types", hostname)
		}
		if _, ok := (remoteMountPath{root: record.Remote, windows: windowsPaths}).Rel(root); ok {
			return nil, fmt.Errorf("host %s already has a broader mount at %s", hostname, record.Remote)
		} else if _, ok := (remoteMountPath{root: root, windows: windowsPaths}).Rel(record.Remote); ok {
			descendants = append(descendants, task)
		} else {
			return nil, fmt.Errorf("host name %s is already in use by another mount", hostname)
		}
	}
	current.mu.Lock()
	current.record.PeerHostname = hostname
	current.record.HostIP = address
	current.record.Remote = root
	current.record.WindowsPaths = windowsPaths
	current.mu.Unlock()
	return descendants, nil
}

func (s *daemonTasks) removeLocked(id TaskID) {
	delete(s.entries, id)
	if len(s.entries) == 0 {
		s.notifyIdle()
	}
}

// The monitor rechecks both streams and tasks, so one pending notification suffices.
func (s *daemonTasks) notifyIdle() {
	select {
	case s.idle <- struct{}{}:
	default:
	}
}

func (s *daemonTasks) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries) != 0
}

func serveTaskCommand(c net.Conn, serve func(net.Conn, Header) error) {
	m, err := readMessage(c)
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	_ = serve(c, m)
}

type resourceStop func() error

// Mounts and tunnels share the account task table and bounded stop operation.
type daemonResourceTask struct {
	mu            sync.Mutex
	record        Resource // Host identity is reserved before mount readiness.
	mount         *registeredMount
	peerAccountID string
	peerUID       TaskID
	peerLeases    []*peerLease // Protected by daemonTasks.mu.
	done          chan struct{}
	stopMu        sync.Mutex
	stop          resourceStop // Cleared once the worker accepts a kill request.
}

type peerLease struct{ conn net.Conn }

func (s *daemonTasks) registerResource(record Resource, cancel context.CancelFunc) (*daemonResourceTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.admitLocked(resourceTaskKind(record.Kind), record.UID)
	if err != nil {
		return nil, err
	}
	record.UID = id
	task := &daemonResourceTask{record: record, done: make(chan struct{}), stop: func() error {
		cancel()
		return nil
	}}
	s.insertLocked(id, task)
	return task, nil
}

func (t *daemonResourceTask) expired() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

func (s *daemonTasks) resourcesForHost(host string) []TaskID {
	var ids []TaskID
	for _, task := range s.resourceTasks() {
		if task.record.Host == host {
			ids = append(ids, task.record.UID)
		}
	}
	return ids
}

const resourceStopTimeout = 20 * time.Second

func (t *daemonResourceTask) requestStop() error {
	t.stopMu.Lock()
	defer t.stopMu.Unlock()
	if t.stop == nil || t.expired() {
		return nil
	}
	if err := t.stop(); err != nil {
		return err
	}
	t.stop = nil
	return nil
}

func (t *daemonResourceTask) stopTask() error {
	if err := t.requestStop(); err != nil {
		return err
	}
	select {
	case <-t.done:
		return nil
	case <-time.After(resourceStopTimeout):
		return errors.New("resource cleanup is still pending")
	}
}

func (s *daemonTasks) finishResource(t *daemonResourceTask) {
	s.mu.Lock()
	s.finishResourceLocked(t)
	s.mu.Unlock()
}

// The registry lock serializes each task's single completion for workers and peers.
func (s *daemonTasks) finishResourceLocked(t *daemonResourceTask) {
	if s.entries[t.record.UID] == t {
		s.removeLocked(t.record.UID)
	}
	close(t.done)
}

func (s *daemonTasks) finishPeerLease(task *daemonResourceTask, lease *peerLease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(task.peerLeases, lease); i >= 0 {
		task.peerLeases = slices.Delete(task.peerLeases, i, i+1)
		if len(task.peerLeases) == 0 {
			s.finishResourceLocked(task)
		}
	}
}

func (s *daemonTasks) registerPeer(peer PeerTask, conn net.Conn) (*daemonResourceTask, *peerLease, error) {
	kind := resourceTaskKind(peer.Kind)
	if kind == TaskInvalid || peer.UID == 0 {
		return nil, nil, fmt.Errorf("invalid peer identity")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return nil, nil, errDaemonDraining
	}
	lease := &peerLease{conn: conn}
	for _, entry := range s.entries {
		if task, ok := entry.(*daemonResourceTask); ok && task.peerAccountID == peer.AccountID && task.peerUID == peer.UID {
			task.peerLeases = append(task.peerLeases, lease)
			return task, lease, nil
		}
	}
	id := peer.UID
	if id.Kind() != kind || s.entries[id] != nil {
		id = s.nextTaskNumberLocked(kind)
	}
	task := &daemonResourceTask{
		record:        Resource{UID: id, Kind: peer.Kind, Detail: peer.Detail, ReadOnly: peer.ReadOnly},
		peerAccountID: peer.AccountID, peerUID: peer.UID,
		peerLeases: []*peerLease{lease}, done: make(chan struct{}),
	}
	task.stop = func() error {
		s.mu.Lock()
		leases := slices.Clone(task.peerLeases)
		s.mu.Unlock()
		if len(leases) == 0 {
			return fmt.Errorf("task %s changed; refresh with ssho pslist", id.String())
		}
		var failures []error
		for _, lease := range leases {
			if err := sendLeaseMessage(lease.conn, "stop"); err != nil {
				failures = append(failures, err)
			}
		}
		if len(failures) == len(leases) {
			return fmt.Errorf("task %s changed; refresh with ssho pslist: %w", id.String(), errors.Join(failures...))
		}
		return nil
	}
	s.insertLocked(id, task)
	return task, lease, nil
}

// Capture all registered identities under one lock. Stop operations release
// registrations themselves, so they run after releasing the registry lock.
func (s *daemonTasks) batchTasks(ids []TaskID) ([]daemonTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tasks := make([]daemonTask, len(ids))
	for i, id := range ids {
		task := s.entries[id]
		if id == 0 || task == nil {
			return nil, fmt.Errorf("task %s changed; refresh with ssho pslist", id.String())
		}
		tasks[i] = task
	}
	return tasks, nil
}

func (s *daemonTasks) stopTaskBatch(ids []TaskID) ([]string, error) {
	if len(ids) == 0 {
		return nil, errors.New("no tasks selected")
	}
	tasks, err := s.batchTasks(ids)
	if err != nil {
		return nil, err
	}
	results := make([]string, len(tasks))
	seen := make(map[TaskID]bool, len(tasks))
	for i, task := range tasks {
		id := ids[i]
		if seen[id] || s.lookupNumber(id) != task {
			continue
		}
		seen[id] = true
		err := task.stopTask()
		if err != nil && s.lookupNumber(id) == task {
			results[i] = err.Error()
		}
	}
	return results, nil
}

func runDaemonResource(c net.Conn, config resourceConfig, tasks *daemonTasks) (result error) {
	enc := jsontext.NewEncoder(c)
	var writeMu sync.Mutex
	write := func(value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return json.MarshalEncode(enc, value)
	}
	defer func() {
		if result != nil {
			logutil.WithID(tasks.log, config.UID.String()).Error(fmt.Sprintf("%s request failed", config.kind()), "error", result)
			_ = write(resourceStartup{Type: "error", Error: result.Error()})
		}
	}()

	config.UID = 0
	if config.Tunnel != nil && !config.Tunnel.Reverse {
		return errors.New("only reverse tunnels run in the daemon")
	}
	config.AccountID = tasks.accountID
	record := config.resource()
	if record.Kind == "" {
		return errors.New("invalid resource configuration")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopDeadline := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })
	defer stopDeadline()
	task, err := tasks.registerResource(record, cancel)
	if err != nil {
		return err
	}
	config.UID = task.record.UID

	defer tasks.finishResource(task)
	defer func() { _ = c.SetReadDeadline(time.Now()) }()
	log := newDiagnosticWriter(logutil.WithID(tasks.log, config.UID.String()), config.kind())
	defer log.Flush()
	replies := make(chan resourceStartupReply)
	go func() {
		dec := jsontext.NewDecoder(c)
		for {
			var reply resourceStartupReply
			if err := json.UnmarshalDecode(dec, &reply); err != nil {
				cancel()
				return
			}
			select {
			case replies <- reply:
			case <-ctx.Done():
				clear(reply.Secret)
				return
			}
			if reply.Type == "commit" {
				return
			}
		}
	}()
	prompt := func(promptCtx context.Context, text string) ([]byte, error) {
		if len(text) > maxSSHPrompt {
			return nil, fmt.Errorf("invalid SSH prompt")
		}
		if err := write(resourceStartup{Type: "prompt", Prompt: text}); err != nil {
			return nil, err
		}
		select {
		case reply := <-replies:
			if reply.Type != "prompt-reply" {
				clear(reply.Secret)
				return nil, errors.New("invalid prompt reply")
			}
			if reply.Error != "" {
				clear(reply.Secret)
				return nil, fmt.Errorf("SSH prompt failed: %s", reply.Error)
			}
			if len(reply.Secret) > maxSSHResponse {
				clear(reply.Secret)
				return nil, fmt.Errorf("invalid SSH secret response")
			}
			return reply.Secret, nil
		case <-promptCtx.Done():
			return nil, promptCtx.Err()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	handoff := func(record Resource, mount *registeredMount, stop resourceStop) error {
		return tasks.handoffResource(ctx, c, write, task, record, mount, replies, stop)
	}
	if config.Tunnel != nil {
		return runReverseTun(ctx, config, log, handoff, prompt)
	}
	return tasks.runNativeMount(ctx, config, log, handoff, prompt)
}

func (s *daemonTasks) handoffResource(ctx context.Context, c net.Conn, write func(any) error, task *daemonResourceTask, ready Resource, mount *registeredMount, ack <-chan resourceStartupReply, stop resourceStop) error {
	task.mu.Lock()
	task.record.Detail, task.record.Remote, task.record.Mountpoint = ready.Detail, ready.Remote, ready.Mountpoint
	task.record.RemoteHome = ready.RemoteHome
	task.record.PeerHostname = ready.PeerHostname
	task.record.HostIP = ready.HostIP
	task.record.WindowsPaths = ready.WindowsPaths
	record := task.record
	task.mu.Unlock()
	if err := write(resourceStartup{Type: "ready"}); err != nil {
		return err
	}
	select {
	case reply := <-ack:
		clear(reply.Secret)
		if reply.Type != "commit" {
			return errors.New("expected resource commit")
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return fmt.Errorf("resource startup acknowledgement timed out")
	}
	task.stopMu.Lock()
	if ctx.Err() != nil {
		task.stopMu.Unlock()
		return fmt.Errorf("resource stopped during startup")
	}
	task.stop = stop
	task.mu.Lock()
	task.mount = mount
	task.mu.Unlock()
	task.stopMu.Unlock()

	logutil.WithID(s.log, record.UID.String()).Info(fmt.Sprintf("%s started", record.Kind))
	// The daemon owns the committed task even if the initiator loses its reply.
	_ = write(resourceStartup{Type: "started", Resource: record})
	_ = c.Close()
	return nil
}

// diagnosticWriter turns diagnostic output into individually identifiable log lines.
type diagnosticWriter struct {
	mu      sync.Mutex
	log     *slog.Logger
	pending string
	kind    string
}

func newDiagnosticWriter(log *slog.Logger, kind string) *diagnosticWriter {
	return &diagnosticWriter{log: log, kind: kind}
}

func (s *diagnosticWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending += string(p)
	for {
		line, rest, ok := strings.Cut(s.pending, "\n")
		if !ok {
			break
		}
		s.log.Warn(fmt.Sprintf("%s: %s", s.kind, cleanText(line)))
		s.pending = rest
	}
	return len(p), nil
}

func (s *diagnosticWriter) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != "" {
		s.log.Warn(fmt.Sprintf("%s: %s", s.kind, cleanText(s.pending)))
		s.pending = ""
	}
}

func requestDaemonShutdown(expected shutdownPlan) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	record, err := existingDaemon()
	if err != nil {
		return err
	}
	if record.UID != expected.Instance {
		return fmt.Errorf("daemon changed; review again")
	}
	dir, err := daemonLocation()
	if err != nil {
		return err
	}
	return sys.WaitForDaemonShutdown(ctx, record.ManagerPID, func() error {
		return shutdownDaemonEndpoint(ctx, dir, record, expected)
	})
}

func shutdownDaemonEndpoint(ctx context.Context, dir string, record Daemon, expected shutdownPlan) error {
	// The account lock file survives shutdown and reset. Keep its identity
	// until ownership is released, then close it before any process-exit wait.
	owner, err := openDaemonOwner(dir)
	if err != nil {
		return err
	}
	defer owner.Close()
	if err := callDaemon(ctx, record.DaemonEndpoint, "Admin.Shutdown", expected, &struct{}{}); err != nil {
		return err
	}
	recordPath := filepath.Join(dir, "daemon.json")
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		lockErr := owner.TryLock()
		if lockErr == nil {
			return nil
		}
		if !errors.Is(lockErr, sys.ErrFileLockBusy) {
			return lockErr
		}
		// Locator removal precedes owner release; absence alone is not exit.
		if r, err := readDaemon(recordPath); err == nil && r.UID != expected.Instance {
			return fmt.Errorf("daemon changed during shutdown; review again")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daemon did not release its account endpoint")
		case <-tick.C:
		}
	}
}

// A task ID already includes its kind. Compare the approved IDs under the admission lock.
type shutdownPlan struct {
	ProtocolVersion uint32
	Instance        string
	Tasks           []TaskID
}

func (s *daemonTasks) shutdownPlan(record Daemon) shutdownPlan {
	s.mu.Lock()
	defer s.mu.Unlock()
	return shutdownPlan{ProtocolVersion: record.ProtocolVersion, Instance: record.UID, Tasks: slices.Sorted(maps.Keys(s.entries))}
}

func readShutdownPlan(ctx context.Context) (shutdownPlan, error) {
	r, err := existingDaemon()
	if err != nil {
		return shutdownPlan{}, err
	}
	var plan shutdownPlan
	err = callDaemon(ctx, r.DaemonEndpoint, "Admin.Plan", struct{}{}, &plan)
	return plan, err
}

var errShutdownChanged = errors.New("tasks changed; review again")

// A signal delivered to this process has no external review. An administrative
// request supplies the exact task set the user approved.
func (s *daemonTasks) beginShutdown(review *shutdownPlan) ([]daemonTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if review != nil && !slices.Equal(slices.Sorted(maps.Keys(s.entries)), review.Tasks) {
		return nil, errShutdownChanged
	}
	if s.draining {
		return nil, fmt.Errorf("daemon is already shutting down")
	}
	s.draining = true
	return slices.Collect(maps.Values(s.entries)), nil
}

func (s *daemonTasks) resumeAdmission() {
	s.mu.Lock()
	s.draining = false
	s.mu.Unlock()
}

func (s *daemonTasks) isShuttingDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

func (s *daemonTasks) shutdown(record Daemon, expected shutdownPlan) error {
	if record.ProtocolVersion != expected.ProtocolVersion || record.UID != expected.Instance {
		return errShutdownChanged
	}
	return s.stopTasks(&expected)
}

func (s *daemonTasks) stopTasks(review *shutdownPlan) error {
	stops, err := s.beginShutdown(review)
	if err != nil {
		return err
	}
	if len(stops) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	result := make(chan error)
	go func() {
		var workers sync.WaitGroup
		failures := make([]error, len(stops))
		for i, task := range stops {
			workers.Go(func() {
				if err := task.stopTask(); err != nil {
					failures[i] = fmt.Errorf("task stop failed: %w", err)
				}
			})
		}
		workers.Wait()
		err := errors.Join(failures...)
		if err != nil {
			s.resumeAdmission()
		}
		select {
		case result <- err:
		case <-ctx.Done():
			// The caller timed out. Admission stays closed until all stops finish.
			if err == nil {
				s.resumeAdmission()
			}
		}
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return fmt.Errorf("daemon task cleanup timed out; shutdown stopped")
	}
}
