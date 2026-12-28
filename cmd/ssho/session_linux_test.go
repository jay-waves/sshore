//go:build integration && linux

package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The session lifecycle tests below require the delegated cgroup setup from
// the Fedora Docker fixture started by tests/integration/ssh_docker.sh.
func sessionTestLaunch(t *testing.T, dir string) ptyLaunch {
	t.Helper()
	binary := os.Getenv("SSHO_TEST_CGROUP")
	if binary == "" {
		t.Skip("run in the disposable Fedora fixture with a delegated cgroup")
	}
	return ptyLaunch{Worker: filepath.Join(filepath.Dir(binary), "ssho-pty"), Directory: dir, Home: dir,
		Environment: []string{"HOME=" + dir, "SHELL=/bin/sh", "PATH=/usr/bin:/bin"}}
}

func TestTerminalWorkerLifecycle(t *testing.T) {
	var manager sessionManager
	launch := sessionTestLaunch(t, t.TempDir())
	// Record the PID before exec so the test can kill only its own worker.
	launch.Environment = append(launch.Environment, "WORKER="+launch.Worker)
	launch.Worker = filepath.Join(launch.Home, "launch")
	if err := os.WriteFile(launch.Worker, []byte("#!/bin/sh\necho $$ > \"$HOME/pid\"\nexec \"$WORKER\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	launch.Command = []string{"/bin/sh", "-c", "read line"}
	launch.Output, launch.Stderr = io.Discard, os.Stderr
	start := func(id TaskID) int {
		t.Helper()
		if _, _, err := manager.startPTY(id, launch); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { manager.closePTY(id) })
		data, err := os.ReadFile(filepath.Join(launch.Home, "pid"))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 1 {
			t.Fatalf("invalid worker PID %q", data)
		}
		return pid
	}
	const first = TaskID(TaskShell) | 0x10
	const second = first + 16
	pid := start(first)
	if start(second) != pid {
		t.Fatal("compatible terminals did not share a worker")
	}
	worker, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Release()
	if err := worker.Kill(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []TaskID{first, second} {
		select {
		case <-manager.lookupPTY(id).done:
		case <-time.After(5 * time.Second):
			t.Fatalf("task %v still waiting after worker crash", id)
		}
		if _, err := manager.waitPTY(id); err == nil {
			t.Fatalf("task %v reported success after worker crash", id)
		}
	}
	// Recover while the failed tasks are still registered.
	const third = second + 16
	const fourth = third + 16
	recovered := start(third)
	if recovered == pid || start(fourth) != recovered {
		t.Fatal("failed to share a replacement worker")
	}
	manager.closePTY(third)
	if manager.inspectPTY(fourth).PID <= 0 {
		t.Fatal("remaining terminal stopped responding")
	}
	manager.closePTY(fourth)
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", recovered)); !os.IsNotExist(err) {
		t.Fatalf("worker %d was not reaped: %v", recovered, err)
	}
}

func TestTerminalSession(t *testing.T) {
	var manager sessionManager
	home := t.TempDir()
	work := filepath.Join(home, "work")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	config := sessionTestLaunch(t, home)
	var id TaskID = TaskID(TaskShell)
	create := func(parent *terminalSession) *terminalSession {
		t.Helper()
		id += 16
		session, err := manager.Create(sessionConfig{ID: id, Process: config, Parent: parent})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(session.Close)
		return session
	}
	type frontend struct {
		conn   net.Conn
		lines  <-chan string
		stream *sessionAttachment
		state  Shell
		key    string
	}
	attach := func(session *terminalSession, key string, startup attachOptions, existing bool) frontend {
		t.Helper()
		client, terminal := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		lines := make(chan string, 256)
		go func() {
			defer close(lines)
			for scanner := bufio.NewScanner(client); scanner.Scan(); {
				lines <- scanner.Text()
			}
		}()
		p := frontend{conn: client, lines: lines, stream: newAttachment(terminal)}
		t.Cleanup(func() { p.stream.Disconnect() })
		startup.TreeKey, startup.Size, startup.Term, startup.Existing = key, ptySize{Cols: 80, Rows: 24}, "xterm", existing
		err := session.Attach(p.stream, startup, func(key string, state Shell) error {
			p.key, p.state = key, state
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	expectState := func(p frontend, command, value string, pid int) {
		t.Helper()
		_ = p.conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprintln(p.conn, command); err != nil {
			t.Fatal(err)
		}
		want := "SESSION_STATE=" + strconv.Itoa(pid) + ":" + value
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case line, ok := <-p.lines:
				if !ok {
					t.Fatal("terminal output closed before reporting process state")
				}
				if strings.TrimSpace(line) == want {
					return
				}
			case <-timer.C:
				t.Fatalf("process did not report %q before timeout", want)
			}
		}
	}
	disconnect := func(p frontend) {
		t.Helper()
		if !p.stream.Disconnect() {
			t.Fatal("disconnect did not release input")
		}
	}

	parent := create(nil)
	root := attach(parent, "", attachOptions{NoProfile: true}, false)
	const report = `printf '\nSESSION_STATE=%s:%s\n' "$$" "$value"`
	expectState(root, "cd work; value=parent; "+report, "parent", root.state.PID)

	// Entering a child suspends the parent's terminal without ending its shell.
	release, ok := parent.Hold(root.key)
	if !ok {
		t.Fatal("could not reserve the parent's terminal")
	}
	defer release()
	disconnect(root)
	child := create(parent)
	program := `value=child; while IFS= read -r request; do ` + report + `; done`
	first := attach(child, root.key, attachOptions{Argv: []string{"/bin/sh", "-c", program}}, false)
	expectState(first, "report", "child", first.state.PID)
	if retained := parent.RetainedChildren(); len(retained) != 0 {
		t.Fatalf("unpinned child listed for retention: %v", retained)
	}
	_, until, err := child.PinActive(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	disconnect(first)
	want := Shell{Instance: child.shell.Instance, PinUntil: until}
	if got := parent.RetainedChildren(); len(got) != 1 || got[0] != want {
		t.Fatalf("retained children after timed detach = %v, want [%v]", got, want)
	}

	client, terminal := net.Pipe()
	failed := newAttachment(terminal)
	err = child.Attach(failed, attachOptions{Existing: true, TreeKey: root.key, Size: ptySize{Cols: 80, Rows: 24}}, func(string, Shell) error { return io.ErrClosedPipe })
	failed.Close()
	_ = client.Close()
	if err != io.ErrClosedPipe || child.Shell().PinUntil != until {
		t.Fatalf("failed attach lost retention: %v", err)
	}

	resumed := attach(child, root.key, attachOptions{}, true)
	if resumed.state.Pinned || child.Shell().Pinned {
		t.Fatal("successful attach retained the detach deadline")
	}
	expectState(resumed, "report", "child", first.state.PID)
	// Losing the data channel releases input even with no control protocol.
	if err := resumed.conn.Close(); err != nil {
		t.Fatal(err)
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for child.attachment() != nil {
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatal("terminal EOF left the child's input reserved")
		}
	}
	returned := attach(parent, root.key, attachOptions{}, true)
	expectState(returned, report, "parent", root.state.PID)
	if directory := parent.WorkingDirectory(); directory != work {
		t.Fatalf("resumed directory = %q, want %q", directory, work)
	}
	if child.Shell().State == taskExited {
		t.Fatal("disconnect removed the live child")
	}
}

type observedTerminalWrite struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (s *observedTerminalWrite) Write(data []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	return s.Conn.Write(data)
}

func TestTerminalSlowAttach(t *testing.T) {
	for _, phase := range []string{"ready", "replay"} {
		t.Run(phase, func(t *testing.T) {
			var manager sessionManager
			session, err := manager.Create(sessionConfig{ID: TaskID(TaskShell) | 0x10, Process: sessionTestLaunch(t, t.TempDir())})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(session.Close)
			pipe := func() (net.Conn, net.Conn) {
				client, server := net.Pipe()
				t.Cleanup(func() {
					_ = client.Close()
					_ = server.Close()
				})
				return client, server
			}
			const mode = "\x1b[?2004h"
			opts := attachOptions{Term: "xterm", Size: ptySize{Cols: 80, Rows: 24},
				Argv: []string{"/bin/sh", "-c", `printf '\033[?2004h'; read -r line`}}
			if phase == "replay" {
				client, stream := pipe()
				front := newAttachment(stream)
				if err := session.Attach(front, opts, nil); err != nil {
					t.Fatal(err)
				}
				_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
				buf := make([]byte, len(mode))
				if _, err := io.ReadFull(client, buf); err != nil || string(buf) != mode {
					t.Fatalf("could not seed the terminal mode to replay: %q, %v", buf, err)
				}
				if !front.Disconnect() {
					t.Fatal("disconnect did not release input")
				}
				opts.Existing, opts.Argv, opts.NoLogin, opts.NoProfile = true, nil, false, false
			}
			_, data := pipe()
			started := make(chan struct{})
			var ready func(string, Shell) error
			if phase == "replay" {
				data = &observedTerminalWrite{Conn: data, started: started}
			}
			front := newAttachment(data)
			if phase == "ready" {
				_, control := pipe()
				go func() {
					select {
					case <-front.Done():
					case <-t.Context().Done():
					}
					_ = control.Close()
				}()
				ready = func(string, Shell) error {
					close(started)
					_, err := io.WriteString(control, "ready")
					return err
				}
			}
			attached := make(chan error, 1)
			go func() { attached <- session.Attach(front, opts, ready) }()
			select {
			case <-started:
			case err := <-attached:
				t.Fatalf("attachment never wrote %s: %v", phase, err)
			case <-time.After(5 * time.Second):
				t.Fatalf("attachment never wrote %s", phase)
			}

			// Leave the frontend unreadable. Both operations must work before the
			// terminal's write deadline, and Stop must cancel the pending write.
			states := make(chan Shell, 1)
			go func() { states <- session.Shell() }()
			select {
			case snapshot := <-states:
				session.guard.Lock()
				pending := session.pending != nil && session.active == nil
				session.guard.Unlock()
				if !pending || snapshot.PID <= 0 {
					t.Fatalf("expected a pending attachment, got %+v", snapshot)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("slow attachment blocked the session query")
			}
			stopped := make(chan error, 1)
			go func() { stopped <- session.Stop("test stopped session") }()
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("slow attachment blocked session stop")
			}
			select {
			case err := <-attached:
				if err == nil {
					t.Fatal("stopped session accepted the attachment")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("stopping did not cancel the pending attachment")
			}
		})
	}
}
