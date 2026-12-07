package main

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/jay-waves/sshore/internal/tun"
)

// The account daemon reviews shells and resources together for shutdown.
type daemonTask interface {
	stopTask() error
	taskName() string
}

var errDaemonDraining = errors.New("daemon is shutting down")

type daemonTasks struct {
	network     tun.Network
	hostMountMu sync.Mutex
	tunWorkerMu sync.Mutex
	tunWorker   *elevatedTunWorker
	inventoryMu sync.Mutex
	rowsMu      sync.RWMutex
	rows        map[string]liveTaskRow
	log         *slog.Logger
	cgroup      string
	cgroupErr   error
	sessions    tmux.Manager
	draining    bool
	mu          sync.Mutex
	entries     map[TaskID]daemonTask
}

func (s *daemonTasks) closeNetwork() {
	s.network.Close()
	_ = closeLinuxNetworkWorker()
	s.tunWorkerMu.Lock()
	worker := s.tunWorker
	s.tunWorker = nil
	s.tunWorkerMu.Unlock()
	if worker != nil {
		_ = worker.close()
	}
}

func (s *daemonTasks) newShell(name, directory string, env []string, parent *shellTask, hosted bool) (*shellTask, error) {
	s.mu.Lock()
	id := s.nextTaskNumberLocked()
	name, err := s.admitLocked(id, name)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var terminalParent *tmux.Session
	if parent != nil {
		terminalParent = parent.session
	}
	task := &shellTask{
		registry: s, taskID: id, hosted: hosted, environment: env,
	}
	var logger *slog.Logger
	if s.log != nil {
		logger = logutil.WithID(s.log, id.String())
	}
	startTimeout := 15 * time.Second
	if hosted {
		startTimeout = 30 * time.Second
	}
	task.session, err = s.sessions.Create(tmux.SessionConfig{
		Name: name, Parent: terminalParent, Process: task.processConfig(directory),
		Logger:       logger,
		StartTimeout: startTimeout, RetryStart: hosted,
		Events: tmux.Events{
			Changed: s.inventoryChanged, Exit: task.reportTerminalExit,
			Closed: func() {
				s.mu.Lock()
				delete(s.entries, id)
				s.mu.Unlock()
			},
		},
	})
	if err == nil {
		s.insertLocked(id, task)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.inventoryChanged(task.session.Key())
	return task, nil
}

func (s *daemonTasks) shell(id string) *shellTask {
	task, _ := s.lookup(id).(*shellTask)
	return task
}

func (s *daemonTasks) taskIDForSessionKey(key string) TaskID {
	if shell := s.shellForSessionKey(key); shell != nil {
		return shell.id()
	}
	return 0
}

func (s *daemonTasks) shellForSessionKey(key string) *shellTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, task := range s.entries {
		if shell, ok := task.(*shellTask); ok && shell.session != nil && shell.session.Key() == key {
			return shell
		}
	}
	return nil
}

func (s *daemonTasks) nextTaskNumberLocked() TaskID {
	for {
		if uid := newTaskNumber(); s.entries[uid] == nil {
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
func (s *daemonTasks) admitLocked(id TaskID, name string) (string, error) {
	if s.draining {
		return "", errDaemonDraining
	}
	if id == 0 {
		return "", fmt.Errorf("invalid task ID")
	}
	if s.entries[id] != nil {
		return "", fmt.Errorf("task already exists")
	}
	if name == "" {
		name = id.String()
	} else {
		if err := validAlias(name); err != nil {
			return "", err
		}
		for _, existing := range s.entries {
			if existing.taskName() == name {
				return "", fmt.Errorf("%s: %w", name, errObjectNameInUse)
			}
		}
	}
	return name, nil
}

func (s *daemonTasks) lookup(id string) daemonTask {
	return s.lookupNumber(taskNumber(id))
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
		if resource, ok := task.(*daemonResourceTask); ok {
			result = append(result, resource)
		}
	}
	return result
}

type hostMountRequest struct {
	ID                      TaskID
	Hostname, Address, Root string
	WindowsPaths            bool
}

func (s *daemonTasks) prepareHostMount(id TaskID, hostname, address, root string, windowsPaths bool) error {
	s.hostMountMu.Lock()
	defer s.hostMountMu.Unlock()

	var descendants []*daemonResourceTask
	var current *daemonResourceTask
	for _, task := range s.resourceTasks() {
		task.mu.Lock()
		record := task.record
		task.mu.Unlock()
		if record.UID == id {
			current = task
			continue
		}
		if record.Kind != "mount" || !strings.EqualFold(record.PeerHostname, hostname) {
			continue
		}
		if record.HostIP != "" && address != "" && record.HostIP != address {
			return fmt.Errorf("hostname %s is already used by another remote host", hostname)
		}
		if record.WindowsPaths != windowsPaths {
			return fmt.Errorf("hostname %s reported inconsistent path types", hostname)
		}
		switch {
		case mnt.RootContains(record.Remote, root, windowsPaths):
			return fmt.Errorf("host %s already has a broader mount at %s", hostname, record.Remote)
		case mnt.RootContains(root, record.Remote, windowsPaths):
			descendants = append(descendants, task)
		default:
			return fmt.Errorf("host name %s is already in use by another mount", hostname)
		}
	}
	if current == nil {
		return fmt.Errorf("mount task %s no longer exists", id)
	}
	s.mu.Lock()
	if s.entries[id] != current {
		s.mu.Unlock()
		return fmt.Errorf("mount task %s no longer exists", id)
	}
	current.mu.Lock()
	current.record.PeerHostname = hostname
	current.record.HostIP = address
	current.record.Remote = root
	current.record.WindowsPaths = windowsPaths
	current.mu.Unlock()
	s.mu.Unlock()
	for _, task := range descendants {
		task.mu.Lock()
		remote := task.record.Remote
		task.mu.Unlock()
		if _, err := task.stopSession(); err != nil {
			return fmt.Errorf("cannot replace nested mount %s: %w", remote, err)
		}
	}
	return nil
}

func (s *daemonTasks) servePrepareHostMount(w http.ResponseWriter, r *http.Request) {
	var request hostMountRequest
	if !readDaemonBody(w, r, &request) {
		return
	}
	if request.ID == 0 || request.Hostname == "" || !validOperationPath(request.Root) {
		_ = json.MarshalWrite(w, resourceReply{Error: "invalid host mount identity"})
		return
	}
	if err := s.prepareHostMount(request.ID, request.Hostname, request.Address, request.Root, request.WindowsPaths); err != nil {
		_ = json.MarshalWrite(w, resourceReply{Error: err.Error()})
		return
	}
	_ = json.MarshalWrite(w, resourceReply{})
}

func (s *daemonTasks) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries) != 0
}

func (s *daemonTasks) open(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		http.Error(w, "task stream upgrade requires an empty request body", http.StatusBadRequest)
		return
	}
	id := r.PathValue("id")
	task := s.shell(id)
	if task == nil || r.URL.Query().Get("native") == "1" && task.hosted {
		http.Error(w, "task no longer exists", 404)
		return
	}
	serveDaemonStream(w, r, func(c net.Conn) { serveTaskCommand(c, task.serveTask) })
}

func serveTaskCommand(c net.Conn, serve func(net.Conn, message) error) {
	m, err := readMessage(c)
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	_ = serve(c, m)
}

type resourceMutation struct {
	Kind, Ref string
	ID        TaskID
}

type resourceReply struct {
	Error    string   `json:",omitempty"`
	Failures []string `json:",omitempty"`
	Retained []bool   `json:",omitempty"`
}

// Mounts and tunnels share the account task table and bounded stop operation.
type daemonResourceTask struct {
	mu      sync.Mutex
	record  resourceRecord // Host identity is reserved before mount readiness.
	mount   *registeredMount
	done    chan struct{}
	stopMu  sync.Mutex
	stop    func() error // Cleared once the worker accepts the stop request.
	suspend func() error
}

func (s *daemonTasks) registerResource(record resourceRecord, cancel context.CancelFunc) (*daemonResourceTask, error) {
	s.mu.Lock()
	if record.UID == 0 {
		record.UID = s.nextTaskNumberLocked()
	}
	name, err := s.admitLocked(record.UID, record.Name)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	record.Name = name
	task := &daemonResourceTask{record: record, done: make(chan struct{}), stop: func() error {
		cancel()
		return nil
	}}
	s.insertLocked(record.UID, task)
	s.mu.Unlock()
	s.inventoryChanged(record.UID.String())
	return task, nil
}

func (t *daemonResourceTask) taskName() string {
	return t.record.Name
}
func (t *daemonResourceTask) expired() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

func (s *daemonTasks) serveResourcesForHost(w http.ResponseWriter, r *http.Request) {
	var host string
	if !readDaemonBody(w, r, &host) {
		return
	}
	var rows []resourceView
	for _, task := range s.resourceTasks() {
		if task.record.Host == host {
			task.mu.Lock()
			rows = append(rows, viewRecord(task.record))
			task.mu.Unlock()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, rows)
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

func (t *daemonResourceTask) stopSession() (bool, error) {
	t.stopMu.Lock()
	if t.suspend != nil {
		defer t.stopMu.Unlock()
		if t.stop == nil || t.expired() {
			return false, nil
		}
		err := t.suspend()
		return err == nil, err
	}
	t.stopMu.Unlock()
	return false, t.stopTask()
}

func (t *daemonResourceTask) stopTask() error {
	if err := t.requestStop(); err != nil {
		return err
	}
	timer := time.NewTimer(resourceStopTimeout)
	defer timer.Stop()
	select {
	case <-t.done:
		return nil
	case <-timer.C:
		return errors.New("resource cleanup is still pending")
	}
}

func (s *daemonTasks) finishResource(t *daemonResourceTask) {
	s.mu.Lock()
	delete(s.entries, t.record.UID)
	t.mu.Lock()
	close(t.done)
	t.mu.Unlock()
	s.mu.Unlock()
	s.inventoryChanged(t.record.UID.String())
}

func (s *daemonTasks) serveTaskStop(w http.ResponseWriter, r *http.Request) {
	var ids []TaskID
	if readDaemonBody(w, r, &ids) {
		_ = json.MarshalWrite(w, s.stopTaskBatch(ids))
	}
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

func (s *daemonTasks) stopTaskBatch(ids []TaskID) resourceReply {
	if len(ids) == 0 {
		return resourceReply{Error: "no tasks selected"}
	}
	tasks, err := s.batchTasks(ids)
	if err != nil {
		return resourceReply{Error: err.Error()}
	}
	failures := make([]string, len(tasks))
	retained := make([]bool, len(tasks))
	seen := make(map[TaskID]bool, len(tasks))
	for i, task := range tasks {
		id := ids[i]
		if seen[id] || s.lookupNumber(id) != task {
			continue
		}
		seen[id] = true
		var err error
		if resource, ok := task.(*daemonResourceTask); ok {
			retained[i], err = resource.stopSession()
		} else {
			err = task.stopTask()
		}
		if err != nil && s.lookupNumber(id) == task {
			failures[i] = err.Error()
		}
	}
	return resourceReply{Failures: failures, Retained: retained}
}

func (t *daemonResourceTask) matches(change resourceMutation) bool {
	return t.record.Kind == change.Kind && (t.record.Name == change.Ref || t.record.UID == taskNumber(change.Ref))
}

// Resolve all confirmed identities before stopping any workers.
func (s *daemonTasks) confirmedResourceStops(changes []resourceMutation) ([]*daemonResourceTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stops := make([]*daemonResourceTask, len(changes))
	selected := make(map[TaskID]struct{}, len(changes))
	for i, change := range changes {
		id := change.ID
		_, duplicate := selected[id]
		if id == 0 || duplicate || validSession(change.Ref) != nil {
			return nil, fmt.Errorf("invalid confirmed resource selection")
		}
		switch change.Kind {
		case "mount", "tunnel":
			task, _ := s.entries[id].(*daemonResourceTask)
			if task == nil || !task.matches(change) {
				return nil, fmt.Errorf("%s/%s changed; review again", change.Kind, change.Ref)
			}
			stops[i] = task
			selected[id] = struct{}{}
		default:
			return nil, fmt.Errorf("invalid confirmed resource type")
		}
	}
	return stops, nil
}

func (s *daemonTasks) serveConfirmedResourceStops(w http.ResponseWriter, r *http.Request) {
	var changes []resourceMutation
	if !readDaemonBody(w, r, &changes) {
		return
	}
	stops, err := s.confirmedResourceStops(changes)
	if err != nil {
		_ = json.MarshalWrite(w, resourceReply{Error: err.Error()})
		return
	}
	failures := make([]string, len(stops))
	retained := make([]bool, len(stops))
	// Each worker owns its result slot and can signal even if the caller leaves.
	finished := make(chan struct{}, len(stops))
	for i, task := range stops {
		go func() {
			kept, err := task.stopSession()
			retained[i] = kept
			if err != nil {
				failures[i] = err.Error()
			}
			finished <- struct{}{}
		}()
	}
	for range stops {
		select {
		case <-finished:
		case <-r.Context().Done():
			return
		}
	}
	_ = json.MarshalWrite(w, resourceReply{Failures: failures, Retained: retained})
}

func daemonResourceRequest(ctx context.Context, path string, input any) (resourceReply, error) {
	var reply resourceReply
	record, err := existingDaemonRecord()
	if err == nil {
		err = daemonJSON(ctx, record, path, input, &reply)
	}
	if err == nil && reply.Error != "" {
		err = fmt.Errorf("%s", reply.Error)
	}
	return reply, err
}

var errObjectNameInUse = errors.New("name is already in use")
