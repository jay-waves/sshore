package mountfs

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// The native volume stays mounted. Each SFTP connection has its own backend
// and handles, so a disconnect never replays operations on a new connection.
type liveMount struct {
	mu             sync.Mutex
	worker         context.Context
	config         Config
	session        *mountSession
	sessionContext context.Context
	root           string
	windowsPaths   bool
	connecting     *mountReconnect
}

type mountReconnect struct {
	cancel  context.CancelCauseFunc
	done    chan struct{}
	backend *backendFS
	err     error
}

func (m *liveMount) backend() (*backendFS, error) {
	m.mu.Lock()
	if err := m.worker.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if m.session != nil && m.sessionContext.Err() == nil {
		backend := m.session.backend
		m.mu.Unlock()
		return backend, nil
	}
	if attempt := m.connecting; attempt != nil {
		m.mu.Unlock()
		<-attempt.done
		return attempt.backend, attempt.err
	}
	previous := m.session
	m.session = nil
	ctx, cancel := context.WithCancelCause(m.worker)
	attempt := &mountReconnect{cancel: cancel, done: make(chan struct{})}
	m.connecting = attempt
	m.mu.Unlock()

	if previous != nil {
		previous.close()
	}
	timeout := m.config.StartupTimeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	deadline := time.AfterFunc(timeout, func() {
		cancel(fmt.Errorf("mount reconnect timed out after %s", timeout))
	})
	session, err := openMountSession(ctx, cancel, m.config)
	if !deadline.Stop() {
		<-ctx.Done()
	}
	if err == nil && (m.root != session.root || m.windowsPaths != session.windowsPaths) {
		err = fmt.Errorf("mount source changed after reconnect")
	}
	m.mu.Lock()
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if err == nil {
		m.session, m.sessionContext = session, ctx
		attempt.backend = session.backend
		go func() {
			<-ctx.Done()
			session.close()
		}()
	}
	m.connecting = nil
	attempt.err = err
	close(attempt.done)
	m.mu.Unlock()
	if err != nil {
		cancel(err)
		if session != nil {
			session.close()
		}
	}
	return attempt.backend, err
}

func (m *liveMount) close() {
	m.mu.Lock()
	session := m.session
	m.session = nil
	if m.connecting != nil {
		m.connecting.cancel(context.Canceled)
	}
	m.mu.Unlock()
	if session != nil {
		session.close()
	}
}

func (m *liveMount) serve(mount nativeMount, done <-chan struct{}, service Lifecycle) error {
	for {
		select {
		case reply := <-service.Suspend:
			m.close()
			reply(nil)
		case reply := <-service.Stop:
			stopped, err := stopFTPMount(m.worker, mount, func(error) { m.close() }, 10*time.Second)
			reply(err)
			if stopped {
				return err
			}
		case <-done:
			return nil
		case <-m.worker.Done():
			_, err := stopFTPMount(m.worker, mount, func(error) { m.close() }, 10*time.Second)
			return err
		}
	}
}
