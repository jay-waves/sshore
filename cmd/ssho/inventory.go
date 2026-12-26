package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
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
