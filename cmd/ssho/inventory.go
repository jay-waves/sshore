package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"time"
)

const localInventoryHost = "\x00local"

// An attached client cannot collide with an SSH host name or an IPv6 address.
const originHostKey = "\x00origin"

const (
	taskActive   = "active"
	taskDetached = "detached"
	taskWaiting  = "waiting"
	taskStarting = "starting"
	taskUnknown  = "unknown"
	taskExited   = "exited"
)

func taskHiddenFromInventory(state string) bool {
	return state == taskStarting || state == taskExited
}

func taskStateCode(state string) string {
	switch state {
	case taskActive:
		return "R"
	case taskWaiting:
		return "S"
	case taskDetached:
		return "T"
	case taskUnknown:
		return "?"
	default:
		return state
	}
}

func taskDisplayID(code string, current bool) string {
	code = cleanText(code)
	if code == "" {
		code = "-"
	}
	if current {
		code += "*"
	}
	return code
}

func hostDisplayLabel(host string) string {
	if host == localInventoryHost {
		return "local"
	}
	if host == originHostKey {
		return "origin"
	}
	return cleanText(host)
}

func compareInventoryHosts(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == localInventoryHost:
		return -1
	case b == localInventoryHost:
		return 1
	default:
		return cmp.Compare(a, b)
	}
}

const inventoryStateHelp = `Task states
  R  Running
  S  Waiting for terminal control
  T  Detached session (can keep running)
  ?  Unknown

Starting and exited tasks are omitted.
`

func (s Shell) taskRef() TaskRef {
	host := s.Host
	if host == "" || host == localInventoryHost {
		host = localInventoryHost
	} else {
		endpoint := s.HostInfo.Address
		if endpoint != "" {
			if s.HostInfo.Port != "" {
				endpoint = net.JoinHostPort(endpoint, s.HostInfo.Port)
			}
			if s.HostInfo.User != "" {
				endpoint = s.HostInfo.User + "@" + endpoint
			}
			host = endpoint
		}
	}
	return TaskRef{Host: host, ID: s.Instance}
}

type inventory struct {
	LocalHost *HostInfo  `json:"local_host,omitempty"`
	Resources []Resource `json:"resources"`
	Shells    []Shell    `json:"shells"`
	Errors    []string   `json:"errors"`
}

func emptyInventory() inventory {
	return inventory{Resources: []Resource{}, Shells: []Shell{}, Errors: []string{}}
}
func mergeInventory(inv inventory, observed []Shell) inventory {
	// Live shells come first. History is already newest first.
	known := make(map[TaskRef]bool, len(inv.Shells))
	for _, shell := range inv.Shells {
		if !taskHiddenFromInventory(shell.State) {
			known[shell.taskRef()] = true
		}
	}
	for _, shell := range observed {
		key := shell.taskRef()
		if !known[key] {
			inv.Shells = append(inv.Shells, shell)
			known[key] = true
		}
	}
	slices.SortStableFunc(inv.Resources, func(a, b Resource) int {
		return cmp.Compare(a.UID, b.UID)
	})
	return inv
}

func collectInventory(activity bool) (inventory, error) {
	inv := emptyInventory()
	root, record, err := accountState(0)
	if err == nil {
		var liveErr error
		inv, liveErr = readLiveInventory(record, "", activity)
		history, historyErr := readHistory(root, record)
		inv = mergeInventory(inv, history.Observed)
		err = errors.Join(liveErr, historyErr)
	}
	if err != nil {
		inv.Errors = append(inv.Errors, cleanText(err.Error()))
	}
	if len(inv.Errors) > 0 {
		return inv, fmt.Errorf("inventory incomplete: %s", strings.Join(inv.Errors, "; "))
	}
	return inv, nil
}

func (s *daemonTasks) appendLiveTasks(inv *inventory, prefix string, activity bool) {
	s.mu.Lock()
	entries := slices.Collect(maps.Values(s.entries))
	s.mu.Unlock()
	for _, entry := range entries {
		switch task := entry.(type) {
		case *shellTask:
			shell := task.session.Shell()
			shell.Hosted = task.hosted
			if shell.State != taskExited && strings.HasPrefix(shell.Instance.String(), prefix) {
				if activity && shell.ProgramLine == "" {
					shell.Foreground = cleanText(task.session.ForegroundName())
				}
				inv.Shells = append(inv.Shells, shell)
			}
		case *daemonResourceTask:
			task.mu.Lock()
			if !task.expired() && strings.HasPrefix(task.record.UID.String(), prefix) {
				resource := task.record
				resource.Peer = task.peerUID != 0
				inv.Resources = append(inv.Resources, resource)
			}
			task.mu.Unlock()
		}
	}
}

func (a *daemonActivity) liveInventory(prefix string, activity bool) inventory {
	inv := emptyInventory()
	inv.LocalHost = &a.host
	a.tasks.appendLiveTasks(&inv, prefix, activity)
	return inv
}

// Live rows exist only in the owning daemon. Never start a daemon for a read.
func readLiveInventory(record Daemon, prefix string, activity bool) (inventory, error) {
	if a := accountActivity.Load(); a != nil && a.record.UID == record.UID {
		return a.liveInventory(prefix, activity), nil
	}
	inv := emptyInventory()
	if record.UID == "" {
		return inv, nil
	}
	if err := checkPeerProtocol(record.ProtocolVersion, "daemon"); err != nil {
		return inv, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	method := "Task.Inventory"
	if activity {
		method = "Task.Activity"
	}
	err := callDaemon(ctx, record.DaemonEndpoint, method, prefix, &inv)
	return inv, err
}

// The setup response advertises only hosted shells owned by the current daemon.
func readHostedShells() ([]Shell, error) {
	record, err := existingDaemon()
	if err != nil {
		return nil, err
	}
	inv, err := readLiveInventory(record, "", true)
	return slices.DeleteFunc(inv.Shells, func(shell Shell) bool { return !shell.Hosted }), err
}
func shellIDFromEnvironment() TaskID {
	return taskNumber(os.Getenv("SSHO_ID"))
}

// localParentIDFromEnvironment accepts an inherited task ID only from an
// ssho-managed shell environment. A stale or user-defined SSHO_ID in an
// ordinary terminal must not make a new local root inherit another task's
// lifetime.
func localParentIDFromEnvironment() TaskID {
	if os.Getenv("SSHO_HOME") == "" {
		return 0
	}
	return shellIDFromEnvironment()
}

func currentShell() selectedTask {
	uid := shellIDFromEnvironment()
	if uid != 0 {
		rows, err := queryRegisteredTasks(taskQuery{Kind: "shell", UID: uid})
		if err == nil && len(rows) == 1 {
			return rows[0]
		}
	}
	return selectedTask{}
}

// Kind limits the published account view to a task type.
type taskQuery struct {
	Kind, Ref        string
	UID, Parent      TaskID
	Detached, Recent bool
}

type selectedTask struct {
	detachedAt time.Time
	attachable bool
	Kind       string
	Ref        TaskRef
	Hosted     bool
	PID        int
	RemoteHost string // Host of a remote attach candidate without a saved direct route.
	Connection *Connection
}

func (t selectedTask) instance() TaskID {
	if t.Hosted || t.Ref.Host != localInventoryHost {
		return t.Ref.ID
	}
	return 0
}

func (s Shell) localCandidate() selectedTask {
	return selectedTask{
		Kind: "shell", Ref: TaskRef{Host: localInventoryHost, ID: s.Instance},
		Hosted: s.Hosted,
	}
}

func (r Resource) localCandidate() selectedTask {
	return selectedTask{Kind: r.Kind, Ref: TaskRef{Host: localInventoryHost, ID: r.UID}}
}

func matchTask(ref string, candidates []selectedTask) (selectedTask, error) {
	var idMatch selectedTask
	var ambiguousRoute bool
	prefix := strings.ToLower(ref)
	for _, target := range candidates {
		if target.Ref.ID == 0 || !strings.HasPrefix(target.Ref.ID.String(), prefix) {
			continue
		}
		if idMatch.Ref.ID != 0 && idMatch.Ref.ID != target.Ref.ID {
			return selectedTask{}, usage("ambiguous task ID %s; use a longer prefix", ref)
		}
		if idMatch.Ref.ID != 0 && idMatch.Ref != target.Ref {
			return selectedTask{}, usage("task ID %s matches multiple accounts", ref)
		}
		if saved, route := idMatch.Connection, target.Connection; idMatch.Ref == target.Ref && saved != nil && route != nil {
			ambiguousRoute = ambiguousRoute || saved.Host != route.Host ||
				saved.Directory != route.Directory || !slices.Equal(saved.SSH, route.SSH)
			continue
		}
		idMatch = target
	}
	if ambiguousRoute {
		return selectedTask{}, usage("multiple saved connections for task %s", idMatch.Ref.ID)
	}
	return idMatch, nil
}

// Resolve live selectors against the daemon's current inventory. The daemon
// checks the full ID again when the caller opens a stream or changes a task.
func queryRegisteredTasks(q taskQuery) ([]selectedTask, error) {
	_, record, err := accountState(time.Second)
	if err != nil {
		return nil, err
	}
	return q.readLive(record)
}

func (q taskQuery) readLive(record Daemon) ([]selectedTask, error) {
	inv, err := readLiveInventory(record, q.UID.String(), false)
	if err != nil {
		return nil, err
	}
	return q.selectLive(inv)
}

func (q taskQuery) selectLive(inv inventory) ([]selectedTask, error) {
	var rows []selectedTask
	for _, shell := range inv.Shells {
		switch q.Kind {
		case "", "shell":
		case "native":
			if shell.Hosted {
				continue
			}
		case "hosted":
			if !shell.Hosted {
				continue
			}
		default:
			continue
		}
		if shell.State == taskExited {
			continue
		}
		row := shell.localCandidate()
		row.PID, row.detachedAt = shell.PID, shell.DetachedAt
		row.attachable = shell.State == taskDetached && !shell.Stopping &&
			(shell.Owner == 0 || shell.Owner == q.Parent)
		rows = append(rows, row)
	}
	for _, resource := range inv.Resources {
		row := resource.localCandidate()
		if q.Kind == "" || q.Kind == row.Kind {
			rows = append(rows, row)
		}
	}

	// Resolve prefixes before filtering busy sessions so ambiguity is stable.
	if !q.Recent && (q.UID != 0 || q.Ref != "") {
		var row selectedTask
		if q.UID != 0 {
			for _, candidate := range rows {
				if candidate.Ref.ID == q.UID {
					row = candidate
					break
				}
			}
		} else {
			var err error
			row, err = matchTask(q.Ref, rows)
			if err != nil {
				return nil, err
			}
		}
		if row.Ref.ID == 0 || q.Detached && !row.attachable {
			return nil, nil
		}
		return []selectedTask{row}, nil
	}
	if q.Detached || q.Recent {
		rows = slices.DeleteFunc(rows, func(row selectedTask) bool { return !row.attachable })
		slices.SortFunc(rows, func(a, b selectedTask) int {
			return cmp.Or(b.detachedAt.Compare(a.detachedAt), cmp.Compare(a.Ref.ID, b.Ref.ID), cmp.Compare(a.Ref.Host, b.Ref.Host))
		})
		if q.Recent && len(rows) > 1 {
			rows = rows[:1]
		}
	}
	return rows, nil
}

// Selection reads the published account view. Opening or stopping the chosen UID
// is a separate authenticated operation against its manager.
func selectCLITask(parsed cliArguments) (selectedTask, error) {
	ref := parsed.task.ref
	if ref == "" {
		return selectedTask{}, nil
	}
	attach := parsed.command == "attach"
	hostedOnly := attach && currentShell().Hosted
	candidates, err := publishedCandidates(parsed.task.ref, attach, hostedOnly)
	if err != nil {
		return selectedTask{}, err
	}
	target, err := matchTask(ref, candidates)
	if err != nil {
		return selectedTask{}, err
	}
	if target.Connection != nil {
		if err := target.Connection.validate(); err != nil {
			return selectedTask{}, err
		}
	}
	if target.RemoteHost != "" && !attach {
		return selectedTask{}, usage("task %s is managed on %s; use an authenticated connection to that account", ref, cleanText(target.RemoteHost))
	}
	if target.Ref.ID == 0 {
		if attach {
			return selectedTask{}, usage("unknown shell ID %s; refresh with ssho pslist", ref)
		}
		return selectedTask{}, usage("unknown task %s; refresh with ssho pslist", ref)
	}
	return target, nil
}

func publishedCandidates(id string, attach, hostedOnly bool) ([]selectedTask, error) {
	root, record, err := accountState(time.Second)
	if err != nil {
		return nil, err
	}
	inv, err := readLiveInventory(record, id, false)
	if err != nil {
		return nil, err
	}
	var candidates []selectedTask
	for _, s := range inv.Shells {
		if taskHiddenFromInventory(s.State) || hostedOnly && !s.Hosted {
			continue
		}
		candidates = append(candidates, s.localCandidate())
	}
	if !attach {
		for _, r := range inv.Resources {
			candidates = append(candidates, r.localCandidate())
		}
	}
	if hostedOnly {
		return candidates, nil
	}
	history, err := readHistory(root, record)
	if err != nil {
		return nil, err
	}
	known := make(map[TaskRef]bool)
	for _, t := range candidates {
		known[t.Ref] = true
	}
	appendCandidate := func(task selectedTask) {
		if known[task.Ref] {
			return
		}
		candidates = append(candidates, task)
		known[task.Ref] = true
	}
	for _, s := range history.Observed {
		ref := s.taskRef()
		if known[ref] || s.Route == nil || s.Owner != 0 {
			continue
		}
		appendCandidate(selectedTask{
			Kind: "shell", Ref: ref,
			Connection: s.Route,
		})
	}
	for _, s := range history.Observed {
		ref := s.taskRef()
		if known[ref] {
			continue
		}
		appendCandidate(selectedTask{Kind: "shell", Ref: ref, RemoteHost: s.Host})
	}
	return candidates, nil
}

func attachmentChoices(candidates []selectedTask) ([]Shell, error) {
	if len(candidates) > 128 {
		return nil, fmt.Errorf("too many shells to list; specify an ID")
	}
	targets := make([]Shell, 0, len(candidates))
	for _, t := range candidates {
		targets = append(targets, Shell{Instance: t.Ref.ID, Hosted: t.Hosted})
	}
	return targets, nil
}

func (s *shellTask) sessionTargets(request targetQuery) (targetReply, error) {
	var reply targetReply
	if request.List {
		reply.Directory = s.session.WorkingDirectory()
	}
	query := taskQuery{Kind: "shell", Parent: s.id(), Ref: request.Ref, Detached: !request.Parent}
	if s.hosted && !request.NativeTargets {
		query.Kind = "hosted"
	}
	query.Recent = query.Ref == "" && query.Detached && !request.List
	rows, err := queryRegisteredTasks(query)
	if err == nil {
		reply.Targets, err = attachmentChoices(rows)
	}
	if err == nil && query.Detached && query.Ref != "" && len(reply.Targets) == 0 {
		err = missingAttachTarget(query.Ref)
	}
	return reply, err
}

func missingAttachTarget(ref string) error {
	return fmt.Errorf("no detached child or idle root matches %q on this host", cleanText(ref))
}
