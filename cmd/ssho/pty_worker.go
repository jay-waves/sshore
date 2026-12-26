package main

import (
	"cmp"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/ptyipc"
)

var errUnknownPTY = errors.New("unknown PTY task")

type ptySize struct{ Cols, Rows int }

type ptyInfo = ptyipc.Info

type ptyLaunch struct {
	NoLogin, NoProfile bool
	// Managed worker settings. Environment applies to the local launcher.
	Environment                       []string
	Directory, Home, HostedExecutable string
	Cols, Rows                        int
	Command                           []string
	Worker, Term                      string
	SetupError                        error
	Output                            io.Writer
	Stderr                            io.Writer
}

type ptyBackend struct {
	client *ptyipc.Client
	path   string
	env    []string
}

type ptyTerminal struct {
	*ptyBackend
	session *ptyipc.Session
	done    chan struct{}
	reports chan ptyInfo
	inspect sync.Mutex
	code    int
	err     error
}

// A worker inherits its environment once. Never share it across different imports.
func (m *sessionManager) acquireWorker(l ptyLaunch) (*ptyBackend, error) {
	for _, t := range m.tasks {
		if t.path == l.Worker && (t.env == nil) == (l.Environment == nil) && slices.Equal(t.env, l.Environment) {
			select {
			case <-t.done:
				continue
			default:
				return t.ptyBackend, nil
			}
		}
	}
	client, err := ptyipc.Dial(l.Worker, l.Environment, l.Stderr)
	if err != nil {
		return nil, err
	}
	return &ptyBackend{client, l.Worker, slices.Clone(l.Environment)}, nil
}

func (m *sessionManager) releaseWorker(b *ptyBackend) {
	for _, t := range m.tasks {
		if t.ptyBackend == b {
			return
		}
	}
	b.client.Close()
}

func (m *sessionManager) startPTY(id TaskID, l ptyLaunch) (io.WriteCloser, ptyInfo, error) {
	if id.Kind() != TaskShell || l.Worker == "" {
		return nil, ptyInfo{}, errors.New("invalid managed terminal")
	}
	m.mu.Lock()
	if m.tasks[id] != nil {
		m.mu.Unlock()
		return nil, ptyInfo{}, errors.New("PTY task already started")
	}
	b, err := m.acquireWorker(l)
	if err != nil {
		m.mu.Unlock()
		return nil, ptyInfo{}, err
	}
	session, err := b.client.NewSession()
	if err != nil {
		m.releaseWorker(b)
		m.mu.Unlock()
		return nil, ptyInfo{}, err
	}
	t := &ptyTerminal{ptyBackend: b, session: session, done: make(chan struct{}), reports: make(chan ptyInfo, 1)}
	if m.tasks == nil {
		m.tasks = make(map[TaskID]*ptyTerminal)
	}
	m.tasks[id] = t
	m.mu.Unlock()
	timer := time.AfterFunc(25*time.Second, func() { session.Close() })
	defer timer.Stop()
	input, info, err := t.start(id, l)
	if err != nil {
		session.Close()
		t.err = err
		close(t.done)
		m.closePTY(id)
		return nil, ptyInfo{}, err
	}
	return input, info, nil
}

func (t *ptyTerminal) start(id TaskID, l ptyLaunch) (io.WriteCloser, ptyInfo, error) {
	s := t.session
	info, err := s.Start(ptyipc.Start{
		ID: id.String(), Term: cmp.Or(l.Term, "xterm-256color"), Rows: cmp.Or(l.Rows, 24), Cols: cmp.Or(l.Cols, 80),
		Directory: l.Directory, Home: l.Home, HostedExecutable: l.HostedExecutable, Command: l.Command,
		NoLogin: l.NoLogin, NoProfile: l.NoProfile,
	})
	if err != nil {
		return nil, info, err
	}
	go func() {
		defer close(t.done)
		t.code, t.err = s.Wait(l.Output, func(report ptyInfo) {
			select {
			case t.reports <- report:
			default:
			}
		})
	}()
	return s.Data, info, nil
}

func (m *sessionManager) lookupPTY(id TaskID) *ptyTerminal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tasks[id]
}

func (m *sessionManager) waitPTY(id TaskID) (int, error) {
	t := m.lookupPTY(id)
	if t == nil {
		return -1, errUnknownPTY
	}
	<-t.done
	return t.code, t.err
}

func (m *sessionManager) cancelPTY(id TaskID) error {
	t := m.lookupPTY(id)
	if t == nil {
		return nil
	}
	select {
	case <-t.done:
		return nil
	default:
	}
	return t.session.Cancel()
}

func (m *sessionManager) closePTY(id TaskID) error {
	t := m.lookupPTY(id)
	if t == nil {
		return nil
	}
	t.session.Close()
	<-t.done
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tasks[id] == t {
		delete(m.tasks, id)
		m.releaseWorker(t.ptyBackend)
	}
	return t.err
}

func (m *sessionManager) resizePTY(id TaskID, cols, rows int) error {
	t := m.lookupPTY(id)
	if t == nil {
		return errUnknownPTY
	}
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return errors.New("invalid PTY size")
	}
	return t.session.Send(ptyipc.Request{Cols: cols, Rows: rows})
}

func (m *sessionManager) redrawPTY(id TaskID) error {
	t := m.lookupPTY(id)
	if t == nil {
		return errUnknownPTY
	}
	return t.session.Send(ptyipc.Request{Signal: "WINCH"})
}

func (m *sessionManager) inspectPTY(id TaskID) ptyInfo {
	t := m.lookupPTY(id)
	if t == nil || !t.inspect.TryLock() {
		return ptyInfo{}
	}
	defer t.inspect.Unlock()
	if t.session.Send(ptyipc.Request{Inspect: true}) != nil {
		return ptyInfo{}
	}
	select {
	case info := <-t.reports:
		return info
	case <-t.done:
	case <-time.After(250 * time.Millisecond):
	}
	return ptyInfo{}
}
