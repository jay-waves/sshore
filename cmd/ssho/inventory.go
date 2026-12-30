package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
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

func (s Shell) taskRef() inventoryRef {
	return inventoryRef{Host: cmp.Or(s.MachineID, s.Host, localInventoryHost), ID: s.Instance}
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
	known := make(map[inventoryRef]bool, len(inv.Shells))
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
	inv.Shells = append(inv.Shells, s.workspace.snapshot(prefix, activity)...)
	for _, entry := range entries {
		switch task := entry.(type) {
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

func shellIDFromEnvironment() TaskID {
	return taskNumber(os.Getenv("SSHO_ID"))
}

type selectedTask struct {
	Kind       string
	Ref        inventoryRef
	Hosted     bool
	RemoteHost string // Host of a remote attach candidate without a saved direct route.
	Connection *Connection
}

func (s Shell) localCandidate() selectedTask {
	return selectedTask{
		Kind: "shell", Ref: inventoryRef{Host: localInventoryHost, ID: s.Instance},
		Hosted: s.Hosted,
	}
}

func (r Resource) localCandidate() selectedTask {
	return selectedTask{Kind: r.Kind, Ref: inventoryRef{Host: localInventoryHost, ID: r.UID}}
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
func selectCLITask(parsed cliArguments) (selectedTask, error) {
	ref := parsed.task.ref
	if ref == "" {
		return selectedTask{}, nil
	}
	attach := parsed.command == "attach"
	candidates, err := publishedCandidates(attach)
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

func publishedCandidates(attach bool) ([]selectedTask, error) {
	root, record, err := accountState(time.Second)
	if err != nil {
		return nil, err
	}
	current := shellIDFromEnvironment()
	inv, err := readLiveInventory(record, "", false)
	if err != nil {
		return nil, err
	}
	hostedOnly := attach && slices.ContainsFunc(inv.Shells, func(s Shell) bool { return s.Instance == current && s.Hosted })
	var candidates []selectedTask
	known := make(map[inventoryRef]bool)
	for _, s := range inv.Shells {
		if taskHiddenFromInventory(s.State) || hostedOnly && !s.Hosted {
			continue
		}
		known[s.taskRef()] = true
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
	appendCandidate := func(task selectedTask) {
		if known[task.Ref] {
			return
		}
		candidates = append(candidates, task)
		known[task.Ref] = true
	}
	for _, s := range history.Observed {
		ref := s.taskRef()
		if known[ref] || s.Route == nil {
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
