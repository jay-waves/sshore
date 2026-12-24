package pty

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/taskid"
	"golang.org/x/crypto/ssh"
)

var errUnknown = errors.New("unknown PTY task")

// A worker inherits its environment once. Never share it across different imports.
type Manager struct {
	mu    sync.Mutex
	tasks map[TaskID]*terminal
}
type backend struct {
	client     *ssh.Client
	path, keys string
	env        []string
}
type terminal struct {
	*backend
	session *ssh.Session
	done    chan struct{}
	reports chan ProcessInfo
	inspect sync.Mutex
	code    int
	err     error
}

// workerConn is the byte stream of an authenticated native worker launch.
// Closing the worker interrupts both pipes, including reads during key exchange.
type workerConn struct {
	io.Reader
	io.Writer
	close func() error
}

func (c *workerConn) Close() error                   { return c.close() }
func (*workerConn) LocalAddr() net.Addr              { return &net.UnixAddr{Name: "ssho", Net: "pipe"} }
func (*workerConn) RemoteAddr() net.Addr             { return &net.UnixAddr{Name: "ssho-pty", Net: "pipe"} }
func (*workerConn) SetDeadline(time.Time) error      { return os.ErrNoDeadline }
func (*workerConn) SetReadDeadline(time.Time) error  { return os.ErrNoDeadline }
func (*workerConn) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }

// startWorkerPipe owns a child and exposes its inherited pipes as an SSH transport.
func startWorkerPipe(cmd *exec.Cmd) (net.Conn, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	conn := &workerConn{Reader: out, Writer: in, close: sync.OnceValue(func() error {
		_ = cmd.Process.Kill()
		in.Close()
		out.Close()
		return cmd.Wait()
	})}
	return conn, nil
}

func (m *Manager) acquire(l Launch) (*backend, error) {
	for _, t := range m.tasks {
		if t.path == l.Worker && t.keys == l.KeyDir && (t.env == nil) == (l.Environment == nil) && slices.Equal(t.env, l.Environment) {
			select {
			case <-t.done:
				continue
			default:
				return t.backend, nil
			}
		}
	}
	private, err := os.ReadFile(filepath.Join(l.KeyDir, "ssho_client"))
	if err != nil {
		return nil, err
	}
	defer clear(private)
	signer, err := ssh.ParsePrivateKey(private)
	if err != nil {
		return nil, err
	}
	public, err := os.ReadFile(filepath.Join(l.KeyDir, "ssho_host.pub"))
	if err != nil {
		return nil, err
	}
	host, _, _, _, err := ssh.ParseAuthorizedKey(public)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(l.Worker, "--stdio-ssh", "--host-key", filepath.Join(l.KeyDir, "ssho_host"), "--authorized-key", filepath.Join(l.KeyDir, "ssho_client.pub"))
	cmd.Env = l.Environment
	cmd.Stderr = l.Stderr
	pipe, err := startWorkerPipe(cmd)
	if err != nil {
		return nil, err
	}
	timer := time.AfterFunc(25*time.Second, func() { pipe.Close() })
	defer timer.Stop()
	config := &ssh.ClientConfig{User: "ssho", HostKeyCallback: ssh.FixedHostKey(host), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}}
	conn, channels, requests, err := ssh.NewClientConn(pipe, "ssho-pty:22", config)
	if err != nil {
		pipe.Close()
		return nil, err
	}
	return &backend{ssh.NewClient(conn, channels, requests), l.Worker, l.KeyDir, slices.Clone(l.Environment)}, nil
}

func (m *Manager) release(b *backend) {
	for _, t := range m.tasks {
		if t.backend == b {
			return
		}
	}
	b.client.Close()
}

func (m *Manager) Start(id TaskID, l Launch) (io.WriteCloser, error) {
	if id.Kind() != taskid.TaskShell || l.KeyDir == "" {
		return nil, errors.New("invalid managed terminal")
	}
	m.mu.Lock()
	if m.tasks[id] != nil {
		m.mu.Unlock()
		return nil, errors.New("PTY task already started")
	}
	b, err := m.acquire(l)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	session, err := b.client.NewSession()
	if err != nil {
		m.release(b)
		m.mu.Unlock()
		return nil, err
	}
	t := &terminal{backend: b, session: session, done: make(chan struct{}), reports: make(chan ProcessInfo, 1)}
	if m.tasks == nil {
		m.tasks = make(map[TaskID]*terminal)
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
		m.Close(id)
		return nil, err
	}
	if l.Started != nil {
		l.Started(info)
	}
	return input, nil
}

func (t *terminal) start(id TaskID, l Launch) (io.WriteCloser, ProcessInfo, error) {
	s := t.session
	var info ProcessInfo
	settings := [][2]string{{"SSHO_ID", id.String()}, {"SSHO_INFO", "1"}, {"SSHO_DIRECTORY", l.Directory}, {"SSHO_HOME", l.Home}, {"SSHO_EXECUTABLE", l.HostedExecutable}}
	if l.NoLogin {
		settings = append(settings, [2]string{"SSHO_NO_LOGIN", "1"})
	}
	if l.NoProfile {
		settings = append(settings, [2]string{"SSHO_NO_PROFILE", "1"})
	}
	for _, item := range settings {
		if item[1] != "" {
			if err := s.Setenv(item[0], item[1]); err != nil {
				return nil, info, err
			}
		}
	}
	if err := s.RequestPty(cmp.Or(l.Term, "xterm-256color"), cmp.Or(l.Rows, 24), cmp.Or(l.Cols, 80), ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 14400, ssh.TTY_OP_OSPEED: 14400}); err != nil {
		return nil, info, err
	}
	in, err := s.StdinPipe()
	if err != nil {
		return nil, info, err
	}
	reports, err := s.StderrPipe()
	if err != nil {
		return nil, info, err
	}
	s.Stdout = l.Output
	if len(l.Command) == 0 {
		err = s.Shell()
	} else {
		for _, arg := range l.Command[1:] {
			if err = s.Setenv("SSHO_ARG", arg); err != nil {
				return nil, info, err
			}
		}
		err = s.Start(l.Command[0])
	}
	if err != nil {
		return nil, info, err
	}
	info, err = readInfo(reports)
	if err != nil {
		return nil, info, fmt.Errorf("PTY startup: %w", err)
	}
	go func() {
		for {
			report, err := readInfo(reports)
			if err != nil {
				return
			}
			select {
			case t.reports <- report:
			case <-t.done:
				return
			}
		}
	}()
	go func() {
		defer close(t.done)
		t.err = s.Wait()
		if exit, ok := errors.AsType[*ssh.ExitError](t.err); ok && exit.Signal() == "" {
			t.code, t.err = exit.ExitStatus(), nil
		} else if t.err != nil {
			t.code = 255
		}
	}()
	return in, info, nil
}

func readInfo(r io.Reader) (ProcessInfo, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return ProcessInfo{}, err
	}
	data := make([]byte, binary.BigEndian.Uint16(header[:]))
	if _, err := io.ReadFull(r, data); err != nil {
		return ProcessInfo{}, err
	}
	fields := strings.Split(string(data), "\x00")
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 || len(fields) != 4 {
		return ProcessInfo{}, errors.New("invalid PTY process information")
	}
	return ProcessInfo{pid, fields[1], fields[2], fields[3]}, nil
}

func (m *Manager) lookup(id TaskID) *terminal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tasks[id]
}
func (m *Manager) Wait(id TaskID) (int, error) {
	t := m.lookup(id)
	if t == nil {
		return -1, errUnknown
	}
	<-t.done
	return t.code, t.err
}
func (m *Manager) Cancel(id TaskID) error {
	t := m.lookup(id)
	if t == nil {
		return nil
	}
	select {
	case <-t.done:
		return nil
	default:
	}
	return t.session.Close()
}
func (m *Manager) Close(id TaskID) error {
	t := m.lookup(id)
	if t == nil {
		return nil
	}
	t.session.Close()
	<-t.done
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tasks[id] == t {
		delete(m.tasks, id)
		m.release(t.backend)
	}
	return t.err
}
func (m *Manager) Resize(id TaskID, cols, rows int) error {
	t := m.lookup(id)
	if t == nil {
		return errUnknown
	}
	if cols < 1 || rows < 1 || cols > 32767 || rows > 32767 {
		return errors.New("invalid PTY size")
	}
	return t.session.WindowChange(rows, cols)
}
func (m *Manager) Signal(id TaskID, name string) error {
	t := m.lookup(id)
	if t == nil {
		return errUnknown
	}
	return t.session.Signal(ssh.Signal(name))
}
func (m *Manager) Redraw(id TaskID) error { return m.Signal(id, "WINCH") }
func (m *Manager) Inspect(id TaskID) ProcessInfo {
	t := m.lookup(id)
	if t == nil || !t.inspect.TryLock() {
		return ProcessInfo{}
	}
	defer t.inspect.Unlock()
	if t.session.Signal("INFO@sshore") != nil {
		return ProcessInfo{}
	}
	select {
	case info := <-t.reports:
		return info
	case <-t.done:
	case <-time.After(250 * time.Millisecond):
	}
	return ProcessInfo{}
}
