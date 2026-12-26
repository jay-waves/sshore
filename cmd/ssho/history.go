package main

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"sync"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/lesismal/arpc"
)

const historyFile = "history.gob"

type History struct {
	Recent   []Connection
	Observed []Shell
	Routes   []identityRoute
}

type identityRoute struct {
	Machine string
	Route   [32]byte
}

// The daemon holds the account owner lock from load through save.
// Readers without a running daemon can read the last atomic publication.
type historyStore struct {
	sync.Mutex
	History
	dirty bool
}

func (h *History) load(root string) error {
	path := filepath.Join(root, historyFile)
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil
	}
	if err := sys.CheckPrivateStatePath(root, true); err != nil {
		return err
	}
	f, err := openPrivateReadOnly(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = gob.NewDecoder(f).Decode(h); err != nil {
		return fmt.Errorf("read history: %w", err)
	}
	for _, r := range h.Recent {
		if err := r.validate(); err != nil {
			return err
		}
	}
	for _, s := range h.Observed {
		if s.Instance == 0 || validSSHDestination(s.Host) != nil {
			return fmt.Errorf("invalid observed shell")
		}
		if s.Route != nil {
			if err := s.Route.validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *historyStore) save(root string) error {
	h.Lock()
	defer h.Unlock()
	if !h.dirty {
		return nil
	}
	if _, err := prepareStateDir(root, ""); err != nil {
		return err
	}
	var b bytes.Buffer
	if err := gob.NewEncoder(&b).Encode(h.History); err != nil {
		return err
	}
	return writeStateFile(filepath.Join(root, historyFile), b.Bytes())
}

func (h *historyStore) read() History {
	h.Lock()
	defer h.Unlock()
	// Connections and their arguments are immutable once published.
	return History{Recent: slices.Clone(h.Recent), Observed: slices.Clone(h.Observed)}
}

func readHistory(root string, record Daemon) (History, error) {
	if a := accountActivity.Load(); a != nil {
		return a.history.read(), nil
	}
	var history History
	var err error
	if record.UID == "" {
		err = history.load(root)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err = callDaemon(ctx, record.DaemonEndpoint, "History.Read", struct{}{}, &history)
	}
	if err != nil {
		return History{}, err
	}
	return history, nil
}

func recentConnections() ([]Connection, error) {
	root, record, err := accountState(time.Second)
	if err != nil {
		return nil, err
	}
	h, err := readHistory(root, record)
	return h.Recent, err
}

func historyWrite[Request, Reply any](method string, req Request, reply *Reply) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	record, err := ensureLocalDaemonContext(ctx)
	if err != nil {
		return err
	}
	return callDaemon(ctx, record.DaemonEndpoint, method, req, reply)
}

func (h *historyStore) register(server *arpc.Server, record Daemon) {
	registerDaemonRPC(server, record, "History.Read", func(context.Context, struct{}) (History, error) { return h.read(), nil })
	registerDaemonRPC(server, record, "History.Attach", func(_ context.Context, s Shell) (struct{}, error) {
		if s.Route == nil || s.Route.Host != s.Host || s.Instance == 0 {
			return struct{}{}, fmt.Errorf("invalid shell route")
		}
		if err := s.Route.validate(); err != nil {
			return struct{}{}, err
		}
		h.Lock()
		defer h.Unlock()
		h.Recent = slices.DeleteFunc(h.Recent, func(r Connection) bool { return r.Host == s.Host })
		h.Recent = prependRecent(h.Recent, *s.Route, 32)
		h.remove(TaskRef{Host: s.Host, ID: s.Instance})
		h.observe(s)
		return struct{}{}, nil
	})
	registerDaemonRPC(server, record, "History.Exit", func(_ context.Context, ref TaskRef) (struct{}, error) {
		h.Lock()
		defer h.Unlock()
		h.remove(ref)
		return struct{}{}, nil
	})
	registerDaemonRPC(server, record, "History.Refresh", func(_ context.Context, r hostShells) (struct{}, error) {
		h.Lock()
		defer h.Unlock()
		h.refresh(r)
		return struct{}{}, nil
	})
	registerDaemonRPC(server, record, "History.Identity", func(_ context.Context, r identityRoute) (bool, error) {
		h.Lock()
		defer h.Unlock()
		if slices.Contains(h.Routes, r) {
			return false, nil
		}
		warn := slices.ContainsFunc(h.Routes, func(old identityRoute) bool { return old.Machine == r.Machine })
		h.Routes = prependRecent(h.Routes, r, 256)
		h.dirty = true
		return warn, nil
	})
}

func prependRecent[Item any](rows []Item, row Item, limit int) []Item {
	return slices.Insert(rows[:min(len(rows), limit-1)], 0, row)
}

func forgetShell(host string, id TaskID) error {
	return historyWrite("History.Exit", TaskRef{Host: host, ID: id}, &struct{}{})
}

// Connection describes only the direct SSH transport. Task identity belongs to Shell.
type Connection struct {
	Host, Directory string
	SSH             []string
}

func (r Connection) validate() error {
	if validSSHDestination(r.Host) != nil {
		return fmt.Errorf("invalid recent connection")
	}
	if r.Directory != "" && !filepath.IsAbs(r.Directory) {
		return fmt.Errorf("invalid recent connection directory")
	}
	if len(r.SSH) > 0 {
		return sshio.ValidateArgs(r.SSH)
	}
	return nil
}

type hostShells struct {
	Host   string
	Peer   HostInfo
	Shells []Shell
}

func syncObservedShells(host string, peer HostInfo, shells []Shell) error {
	return historyWrite("History.Refresh", hostShells{host, peer, shells}, &struct{}{})
}

func (h *historyStore) remove(ref TaskRef) {
	h.Observed = slices.DeleteFunc(h.Observed, func(s Shell) bool { return s.Host == ref.Host && s.Instance == ref.ID })
	h.dirty = true
}

func (h *historyStore) observe(s Shell) {
	s.SeenAt = time.Now()
	// Program arguments and working directories stay on the managing host.
	s.ProgramLine, s.Directory, s.SourceHost = "", "", ""
	s.Hosted = false
	h.Observed = prependRecent(h.Observed, s, 128)
	h.dirty = true
}

// A refresh replaces one destination while retaining locally learned SSH routes.
func (h *historyStore) refresh(r hostShells) {
	routes := make(map[TaskID]*Connection)
	h.Observed = slices.DeleteFunc(h.Observed, func(s Shell) bool {
		if s.Host != r.Host || !sameObservedHost(s.HostInfo, r.Peer) {
			return false
		}
		routes[s.Instance] = s.Route
		return true
	})
	for _, s := range r.Shells {
		if s.Instance == 0 || taskHiddenFromInventory(s.State) {
			continue
		}
		s.Host, s.HostInfo, s.Route = r.Host, r.Peer, routes[s.Instance]
		h.observe(s)
	}
	h.dirty = true
}

func sameObservedHost(a, b HostInfo) bool {
	return a.User == b.User && a.Address == b.Address && a.Port == b.Port
}
