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
type mountScopes struct {
	mu       sync.Mutex
	count    int
	worker   *runningWorker
	abort    context.CancelFunc
	input    io.Writer
	replies  chan string
	options  mountOptions
	base     string
	identity Resource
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

func (s *daemonTasks) findImport(o mountOptions, dest sshio.Destination) *registeredMount {
	for _, t := range s.resourceTasks() {
		t.mu.Lock()
		m := t.mount
		t.mu.Unlock()
		if m == nil || m.owner.Err() != nil || t.expired() {
			continue
		}
		prev := m.options
		d := m.route.Destination
		d.PeerIP = ""
		if prev.Host == o.Host && prev.ReadOnly == o.ReadOnly && prev.NoReconnect == o.NoReconnect &&
			slices.Equal(prev.SSH, o.SSH) && reflect.DeepEqual(d, dest) {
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

func (m *mountScopes) local(root string) string {
	return (remoteMountPath{root: "/", windows: m.identity.WindowsPaths}).Local(m.base, strings.TrimPrefix(root, "/"))
}

// One line per command and reply. Abort on an ambiguous outcome so the
// daemon never reports a revoked directory while the worker still serves it.
func (m *mountScopes) change(id TaskID, root string) (string, error) {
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

func (m *mountScopes) add(record *Resource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.count == 0 {
		return errors.New("mount is stopping")
	}
	root, err := m.change(record.UID, record.Remote)
	if err != nil {
		return err
	}
	record.HostIP, record.PeerHostname = m.identity.HostIP, m.identity.PeerHostname
	record.WindowsPaths, record.RemoteHome = m.identity.WindowsPaths, m.identity.RemoteHome
	record.Remote, record.Mountpoint = root, m.local(root)
	m.count++
	return nil
}

func (m *mountScopes) release(id TaskID) error {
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
