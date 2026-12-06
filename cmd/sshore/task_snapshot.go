package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tmux"
	bolt "go.etcd.io/bbolt"
)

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

const inventoryStateHelp = `Task states
  R  Running
  S  Waiting for terminal control
  T  Detached session (can keep running)
  ?  Unknown

Starting and exited tasks are omitted.
`

type resourceView struct {
	PeerKey      string `json:"peer_key,omitempty"`
	UID          TaskID `json:"uid"`
	ID           string `json:"id"`
	Host         string `json:"host"`
	Detail       string `json:"detail"`
	Mountpoint   string `json:"mountpoint,omitempty"`
	PeerHostname string `json:"peer_hostname,omitempty"`
	ReadOnly     bool   `json:"read_only,omitempty"`
}

func (r resourceView) kindAndName() (string, string) {
	kind, name, _ := strings.Cut(r.ID, "/")
	return kind, name
}

type shellView struct {
	Hosted      bool      `json:"hosted,omitempty"`
	HostInfo    hostInfo  `json:"host_info,omitzero"`
	SourceShell TaskID    `json:"source_shell,omitzero"`
	SourceHost  string    `json:"source_host,omitempty"`
	Owner       TaskID    `json:"owner,omitzero"`
	Pinned      bool      `json:"pinned,omitempty"`
	PinUntil    time.Time `json:"pin_until,omitzero"`
	DetachedAt  time.Time `json:"detached_at,omitzero"`
	Stopping    bool      `json:"stopping,omitempty"`

	Instance       TaskID    `json:"instance,omitzero"`
	Host           string    `json:"host,omitempty"`
	Name           string    `json:"name"`
	State          string    `json:"state"`
	ClientAttached bool      `json:"client_attached,omitempty"`
	Observed       bool      `json:"observed,omitempty"`
	SeenAt         time.Time `json:"seen_at,omitzero"`
	PID            int       `json:"pid"`
	Shell          string    `json:"shell,omitempty"`
	Program        bool      `json:"program,omitempty"`
	ProgramLine    string    `json:"program_line,omitempty"`
	Directory      string    `json:"directory"`
}
type peerView struct {
	Key     string `json:"key,omitempty"`
	Manager string `json:"manager,omitempty"`
	UID     TaskID `json:"uid"`
	ID      string `json:"id"`
	Detail  string `json:"detail"`
}
type inventory struct {
	LocalHost *hostInfo      `json:"local_host,omitempty"`
	Resources []resourceView `json:"resources"`
	Shells    []shellView    `json:"shells"`
	Peers     []peerView     `json:"peers"`
	Errors    []string       `json:"errors"`
}

func (p peerView) taskRef() TaskRef {
	// A resource key disambiguates peers with the same display name.
	return TaskRef{Host: originHostKey + "\x00" + p.Manager + "\x00" + p.Key, ID: p.UID}
}

func emptyInventory() inventory {
	return inventory{Resources: []resourceView{}, Shells: []shellView{}, Peers: []peerView{}, Errors: []string{}}
}
func viewRecord(r resourceRecord) resourceView {
	v := resourceView{PeerKey: r.PeerKey, UID: r.UID, ID: r.Kind + "/" + r.Name, Host: r.Host, PeerHostname: r.PeerHostname, Detail: r.Detail}
	if r.Kind == "mount" {
		v.ReadOnly = r.ReadOnly
		if r.Direction != "->" {
			v.Mountpoint = r.Mountpoint
		}
		v.Detail = sshio.FormatEndpoint(r.Host, r.Remote) + " -> " + r.Mountpoint
	} else if r.Kind == "network" {
		v.Detail = r.HostIP
	}
	return v
}

func excludeLocalResourcePeers(peers []peerView, resources []resourceView) []peerView {
	local := make(map[string]bool, len(resources))
	for _, r := range resources {
		if r.PeerKey != "" {
			local[r.PeerKey] = true
		}
	}
	return slices.DeleteFunc(peers, func(p peerView) bool { return local[p.Key] })
}

func mergeInventory(inv inventory, observed []participatingShell) inventory {
	// Both renderers prefer a live row over a cached observation of the same task.
	known := make(map[TaskRef]int, len(inv.Shells))
	for i, shell := range inv.Shells {
		if !shell.Observed && shell.Instance != 0 && !taskHiddenFromInventory(shell.State) {
			known[TaskRef{Host: observedTaskHost(shell).identity(), ID: shell.Instance}] = i
		}
	}
	for _, row := range observed {
		shell := shellView{HostInfo: row.HostInfo, Host: row.Host, Owner: row.Owner, SourceShell: row.SourceShell, ClientAttached: row.ClientAttached, Instance: row.Instance, Name: row.Name, State: row.State, Observed: true, SeenAt: row.ChangedAt, Pinned: row.Pinned, PinUntil: row.PinUntil, PID: row.PID, Shell: row.Shell, Program: row.Program}
		key := TaskRef{Host: observedTaskHost(shell).identity(), ID: row.Instance}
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

func collectInventory() (inventory, error) {
	inv, err := readPublishedInventory()
	if err != nil {
		inv.Errors = append(inv.Errors, cleanText(err.Error()))
	}
	return inv, inv.incompleteError()
}

func (inv inventory) incompleteError() error {
	if len(inv.Errors) > 0 {
		return fmt.Errorf("inventory incomplete: %s", strings.Join(inv.Errors, "; "))
	}
	return nil
}

type liveTaskRow struct {
	shell    *shellView
	resource *resourceView
}

// Serialize producers so delayed task notifications cannot overwrite a newer
// view. Readers only hold rowsMu while copying completed rows.
func (s *daemonTasks) inventoryChanged(ids ...string) {
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	rows := make([]liveTaskRow, len(ids))
	for i, id := range ids {
		switch task := s.lookup(id).(type) {
		case *shellTask:
			view := task.snapshot()
			if view.State != taskExited {
				view.Hosted = task.Hosted
				rows[i].shell = &view
			}
		case *daemonResourceTask:
			task.mu.Lock()
			if !task.expired() {
				view := viewRecord(task.record)
				rows[i].resource = &view
			}
			task.mu.Unlock()
		}
	}
	s.rowsMu.Lock()
	defer s.rowsMu.Unlock()
	if s.rows == nil {
		s.rows = make(map[string]liveTaskRow)
	}
	for i, row := range rows {
		if row.shell == nil && row.resource == nil {
			delete(s.rows, ids[i])
		} else {
			s.rows[ids[i]] = row
		}
	}
}

func (s *daemonTasks) appendLiveTasks(inv *inventory, prefix string) {
	s.rowsMu.RLock()
	defer s.rowsMu.RUnlock()
	for id, row := range s.rows {
		if !strings.HasPrefix(id, prefix) {
			continue
		}
		if row.shell != nil {
			inv.Shells = append(inv.Shells, *row.shell)
		} else {
			inv.Resources = append(inv.Resources, *row.resource)
		}
	}
}

func (a *daemonActivity) liveInventory(prefix string) inventory {
	inv := emptyInventory()
	inv.LocalHost = a.host.Load()
	a.tasks.appendLiveTasks(&inv, prefix)
	inv.Peers = excludeLocalResourcePeers(a.peerViews(inv.Peers), inv.Resources)
	return inv
}

// Live rows exist only in the owning daemon. Never start a daemon for a read.
func readLiveInventory(record daemonRecord, prefix string) (inventory, error) {
	if a := accountActivity.Load(); a != nil && a.record.UID == record.UID {
		return a.liveInventory(prefix), nil
	}
	inv := emptyInventory()
	if record.Name == "" {
		return inv, nil
	}
	if err := checkPeerVersion(record.Version, "daemon"); err != nil {
		return inv, err
	}
	err := daemonJSONWithTimeout(context.Background(), time.Second, record, daemonInventoryRoute, prefix, &inv)
	return inv, err
}

// The setup response advertises only hosted shells owned by the current daemon.
func readHostedShells() ([]shellView, error) {
	record, err := existingDaemonRecord()
	if err != nil {
		return nil, err
	}
	inv, err := readLiveInventory(record, "")
	return slices.DeleteFunc(inv.Shells, func(shell shellView) bool { return !shell.Hosted }), err
}

func readPublishedInventory() (inventory, error) {
	root, record, err := accountState(0)
	if err != nil {
		return emptyInventory(), err
	}
	inv, liveErr := readLiveInventory(record, "")
	inv, historyErr := loadInventory(root, inv)
	return inv, errors.Join(liveErr, historyErr)
}

func loadInventory(root string, inv inventory) (inventory, error) {
	inv.Peers = excludeLocalResourcePeers(inv.Peers, inv.Resources)
	observed, err := accountParticipation(root)
	if err != nil {
		return mergeInventory(inv, nil), fmt.Errorf("read task history: %w", err)
	}
	return mergeInventory(inv, observed), nil
}

func accountParticipation(root string) (rows []participatingShell, err error) {
	err = historyTransaction(root, false, func(tx *bolt.Tx) error {
		rows, err = participatingShells(tx)
		return err
	})
	return
}
