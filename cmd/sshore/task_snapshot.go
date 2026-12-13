package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tmux"
	bolt "go.etcd.io/bbolt"
)

const localInventoryHost = "\x00local"

// An attached client cannot collide with an SSH host name or an IPv6 address.
const originHostKey = "\x00origin"

const (
	taskActive   = tmux.StateActive
	taskDetached = tmux.StateDetached
	taskWaiting  = tmux.StateWaiting
	taskStarting = tmux.StateStarting
	taskUnknown  = "unknown"
	taskExited   = tmux.StateExited
)

func taskHiddenFromInventory(state string) bool {
	return state == taskStarting || state == taskExited
}

func terminalTaskKind(program bool) string {
	if program {
		return "run"
	}
	return "shell"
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

func taskDisplayID(code, alias string, current bool) string {
	code = cleanText(code)
	if code == "" {
		code = "-"
	}
	suffix := ""
	if alias != "" && alias != code {
		suffix = " (" + cleanText(alias) + ")"
	}
	if current {
		code += "*"
	}
	return code + suffix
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

type resourceView struct {
	Peer         bool   `json:"peer,omitempty"`
	UID          TaskID `json:"uid"`
	Kind         string `json:"kind"`
	Name         string `json:"name,omitempty"`
	Host         string `json:"host"`
	Detail       string `json:"detail"`
	Mountpoint   string `json:"mountpoint,omitempty"`
	PeerHostname string `json:"peer_hostname,omitempty"`
	ReadOnly     bool   `json:"read_only,omitempty"`
}

type shellView struct {
	Hosted     bool      `json:"hosted,omitempty"`
	HostInfo   hostInfo  `json:"host_info,omitzero"`
	SourceHost string    `json:"source_host,omitempty"`
	Owner      TaskID    `json:"owner,omitzero"`
	Pinned     bool      `json:"pinned,omitempty"`
	PinUntil   time.Time `json:"pin_until,omitzero"`
	DetachedAt time.Time `json:"detached_at,omitzero"`
	Stopping   bool      `json:"stopping,omitempty"`

	Instance    TaskID    `json:"instance,omitzero"`
	Host        string    `json:"host,omitempty"`
	Name        string    `json:"name,omitempty"`
	State       string    `json:"state"`
	Observed    bool      `json:"observed,omitempty"`
	SeenAt      time.Time `json:"seen_at,omitzero"`
	PID         int       `json:"pid"`
	Shell       string    `json:"shell,omitempty"`
	Program     bool      `json:"program,omitempty"`
	Foreground  string    `json:"foreground,omitempty"`
	ProgramLine string    `json:"program_line,omitempty"`
	Directory   string    `json:"directory"`
}

func (s shellView) taskRef() TaskRef {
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
			if endpoint != "" {
				host = endpoint
			}
		}
	}
	return TaskRef{Host: host, ID: s.Instance}
}

type inventory struct {
	LocalHost *hostInfo      `json:"local_host,omitempty"`
	Resources []resourceView `json:"resources"`
	Shells    []shellView    `json:"shells"`
	Errors    []string       `json:"errors"`
}

func emptyInventory() inventory {
	return inventory{Resources: []resourceView{}, Shells: []shellView{}, Errors: []string{}}
}
func viewRecord(r ResourceRecord) resourceView {
	v := resourceView{UID: r.UID, Kind: r.Kind, Name: r.Name, Host: r.Host, PeerHostname: r.PeerHostname, Detail: r.Detail}
	if r.Kind == "mount" {
		v.ReadOnly = r.ReadOnly
		if r.Direction != "->" {
			v.Mountpoint = r.Mountpoint
		}
		v.Detail = sshio.FormatEndpoint(r.Host, r.Remote) + " -> " + r.Mountpoint
	} else if r.Kind == "tunnel" {
		v.Detail = r.Detail + " " + r.Direction + " " + r.HostIP
	}
	return v
}

func mergeInventory(inv inventory, observed []observedShell) inventory {
	// Both renderers prefer a live row over a cached observation of the same task.
	known := make(map[TaskRef]int, len(inv.Shells))
	for i, shell := range inv.Shells {
		if !shell.Observed && shell.Instance != 0 && !taskHiddenFromInventory(shell.State) {
			known[shell.taskRef()] = i
		}
	}
	for _, row := range observed {
		shell := row.view()
		key := shell.taskRef()
		if i, ok := known[key]; ok {
			prior := inv.Shells[i]
			if prior.Observed && shell.SeenAt.After(prior.SeenAt) {
				inv.Shells[i] = shell
			}
			continue
		}
		known[key] = len(inv.Shells)
		inv.Shells = append(inv.Shells, shell)
	}
	slices.SortStableFunc(inv.Resources, func(a, b resourceView) int {
		return cmp.Compare(a.UID, b.UID)
	})
	return inv
}

func collectInventory(activity bool) (inventory, error) {
	inv := emptyInventory()
	root, record, err := accountState(0)
	if err == nil {
		var liveErr, historyErr error
		inv, liveErr = readLiveInventory(record, "", activity)
		inv, historyErr = loadInventory(root, inv)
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
	entries := make([]daemonTask, 0, len(s.entries))
	for _, task := range s.entries {
		entries = append(entries, task)
	}
	s.mu.Unlock()
	for _, entry := range entries {
		switch task := entry.(type) {
		case *shellTask:
			view := task.snapshot()
			if view.State != taskExited && strings.HasPrefix(view.Instance.String(), prefix) {
				if activity && !view.Program {
					view.Foreground = cleanText(task.session.ForegroundName())
				}
				inv.Shells = append(inv.Shells, view)
			}
		case *daemonResourceTask:
			task.mu.Lock()
			if !task.expired() && strings.HasPrefix(task.record.UID.String(), prefix) {
				view := viewRecord(task.record)
				view.Peer = task.peerUID != 0
				inv.Resources = append(inv.Resources, view)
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
func readLiveInventory(record daemonRecord, prefix string, activity bool) (inventory, error) {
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
	err := callDaemon(ctx, record.daemonEndpoint, method, prefix, &inv)
	return inv, err
}

// The setup response advertises only hosted shells owned by the current daemon.
func readHostedShells() ([]shellView, error) {
	record, err := existingDaemonRecord()
	if err != nil {
		return nil, err
	}
	inv, err := readLiveInventory(record, "", true)
	return slices.DeleteFunc(inv.Shells, func(shell shellView) bool { return !shell.Hosted }), err
}

func loadInventory(root string, inv inventory) (inventory, error) {
	observed, err := accountObservedShells(root)
	if err != nil {
		return mergeInventory(inv, nil), fmt.Errorf("read task history: %w", err)
	}
	return mergeInventory(inv, observed), nil
}

func accountObservedShells(root string) (rows []observedShell, err error) {
	err = historyTransaction(root, false, func(tx *bolt.Tx) error {
		rows, err = observedShells(tx)
		return err
	})
	return
}
