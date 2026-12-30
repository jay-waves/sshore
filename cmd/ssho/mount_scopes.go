package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

// A task grants one directory. The process, SSH session and volume live until
// the last grant goes away. Only the control exchange needs serialization.
type mountVolume struct {
	mu                             sync.Mutex
	count                          int
	worker                         *runningWorker
	abort                          context.CancelFunc
	input                          io.Writer
	replies                        chan string
	owner                          context.Context
	destination                    sshio.Destination
	ssh                            []string
	host, directory                string
	base, hostname, home           string
	readOnly, noReconnect, windows bool
}

// Wait for a pending first import to be published before looking for its
// worker. Never hold the task registry lock across authentication or I/O.
func (s *daemonTasks) beginImport(ctx context.Context, host string) (func(), error) {
	done := make(chan struct{})
	for {
		pending, loaded := s.importStarts.LoadOrStore(host, done)
		if !loaded {
			return sync.OnceFunc(func() { s.importStarts.Delete(host); close(done) }), nil
		}
		select {
		case <-pending.(chan struct{}):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *daemonTasks) findImport(o mountOptions, dest sshio.Destination) *mountVolume {
	for _, t := range s.resourceTasks() {
		t.mu.Lock()
		m := t.mount
		t.mu.Unlock()
		if m == nil || m.owner.Err() != nil || t.expired() {
			continue
		}
		d := m.destination
		d.PeerIP = ""
		if m.host == o.Host && m.readOnly == o.ReadOnly && m.noReconnect == o.NoReconnect &&
			slices.Equal(m.ssh, o.SSH) && reflect.DeepEqual(d, dest) {
			return m
		}
	}
	return nil
}

// Different SSH accounts or policies must never share a hostname's volume.
func (s *daemonTasks) reserveMountHost(id TaskID, host string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.entries[id].(*daemonResourceTask)
	for _, entry := range s.entries {
		t, ok := entry.(*daemonResourceTask)
		if !ok || t == current {
			continue
		}
		t.mu.Lock()
		occupied := strings.EqualFold(t.record.PeerHostname, host)
		t.mu.Unlock()
		if occupied {
			return fmt.Errorf("mount host %s is busy or has incompatible SSH or mount options", host)
		}
	}
	current.mu.Lock()
	current.record.PeerHostname = host
	current.mu.Unlock()
	return nil
}

func validScopePath(root string) bool {
	return validMountRoot(root) && path.Clean(root) == root && !strings.ContainsRune(root, '\\')
}

func (m *mountVolume) local(root string) string {
	return (remoteMountPath{root: "/", windows: m.windows}).Local(m.base, strings.TrimPrefix(root, "/"))
}

// One line per command and reply. Abort on an ambiguous outcome so the
// daemon never reports a revoked directory while the worker still serves it.
func (m *mountVolume) change(id TaskID, root string) (string, error) {
	timer := time.AfterFunc(resourceStopTimeout/2, m.abort)
	defer timer.Stop()
	if _, err := fmt.Fprintln(m.input, id.String()+root); err != nil {
		m.abort()
		return "", err
	}
	line, ok := <-m.replies
	if ok && line == "error" && root != "" {
		return "", fmt.Errorf("cannot authorize remote directory %q", root)
	}
	value, valid := strings.CutPrefix(line, "ok ")
	if !ok || !valid || (root == "" && value != "") || (root != "" && !validScopePath(value)) {
		m.abort()
		return "", errors.New("mount worker lost the directory authorization")
	}
	return value, nil
}

func (m *mountVolume) add(record *Resource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.count == 0 {
		return errors.New("mount is stopping")
	}
	root, err := m.change(record.UID, record.Remote)
	if err != nil {
		return err
	}
	record.HostIP, record.PeerHostname = m.destination.PeerIP, m.hostname
	record.WindowsPaths, record.RemoteHome = m.windows, m.home
	record.Remote, record.Mountpoint = root, m.local(root)
	m.count++
	return nil
}

func (m *mountVolume) release(id TaskID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.count--
	if m.count == 0 {
		_ = m.worker.stop()
		return m.worker.wait()
	}
	_, err := m.change(id, "")
	if err != nil {
		m.worker.wait()
	}
	return err
}
