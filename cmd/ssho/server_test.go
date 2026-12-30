//go:build integration && (windows || linux)

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
)

func TestMain(m *testing.M) {
	if os.Getenv("SSHO_WORKSPACE_FIXTURE") == "1" {
		scan := bufio.NewScanner(os.Stdin)
		for scan.Scan() {
			if scan.Text() == "quit" {
				return
			}
			fmt.Printf("reply-%d-%s\n", os.Getpid(), scan.Text())
		}
		return
	}
	os.Exit(m.Run())
}

func TestWorkspace(t *testing.T) {
	path := cmp.Or(os.Getenv("SSHO_TEST_WINDOWS_CLIENT"), os.Getenv("SSHO_TEST_CGROUP"))
	if path == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
	}
	exe, _ := os.Executable()
	if runtime.GOOS == "linux" {
		// The login shell launcher selects flags by executable name.
		link := filepath.Join(t.TempDir(), "sh")
		if err := os.Symlink(exe, link); err != nil {
			t.Fatal(err)
		}
		exe = link
	}
	t.Setenv("SHELL", exe)
	t.Setenv("SSHO_WORKSPACE_FIXTURE", "1")
	hub := newWorkspace(&daemonTasks{}, "machine", filepath.Join(filepath.Dir(path), "ssho-pty"+filepath.Ext(path)))
	defer close(hub.done)

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			peer, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer peer.Close(); hub.serve(peer) }()
		}
	}()
	dial := func() net.Conn {
		c, err := net.Dial("tcp4", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(8 * time.Second))
		return c
	}
	var active TaskRef
	var turn uint64
	refs := map[int]TaskRef{}
	var enc *gob.Encoder
	var dec *gob.Decoder
	send := func(op, data string) {
		if err := enc.Encode(frame{Turn: turn, TaskRef: active, Op: op, Data: []byte(data), Cols: 100, Rows: 30}); err != nil {
			t.Fatal(err)
		}
	}
	connect := func() net.Conn {
		c := dial()
		enc = gob.NewEncoder(c)
		dec = gob.NewDecoder(c)
		active = TaskRef{}
		send("attach", "")
		return c
	}
	read := func() frame {
		var f frame
		if err := dec.Decode(&f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	expect := func(op string, id int) {
		for {
			f := read()
			if f.Op == "" {
				continue
			}
			if id != 0 && refs[id].ID == 0 {
				if f.MachineID != "machine" || f.ID&15 != 1 {
					t.Fatalf("invalid shell reference %v in %s: %s %s", f.TaskRef, f.Op, f.Failure, f.Data)
				}
				refs[id] = f.TaskRef
			}
			turn = f.Turn
			active = refs[id]
			if f.Op != op || f.TaskRef != active {
				t.Fatalf("got %s %d %s, want %s %d", f.Op, f.ID, f.Data, op, id)
			}
			return
		}
	}
	ping := func(word string) string {
		send("", word+"\r")
		var text string
		reply := regexp.MustCompile("reply-([0-9]+)-" + word)
		for {
			f := read()
			text += string(f.Data)
			if m := reply.FindStringSubmatch(text); m != nil {
				return m[1]
			}
		}
	}
	rpc := func(f frame) frame {
		if f.Op == "list" {
			var b bytes.Buffer
			rows := hub.snapshot("", false)
			fmt.Fprintf(&b, "%d shells ", len(rows))
			for _, row := range rows {
				if row.Screen {
					b.WriteString("screen ")
				}
				fmt.Fprintf(&b, "shell/%s ", row.Instance)
			}
			return frame{Data: b.Bytes()}
		}
		peer := dial()
		defer peer.Close()
		if err := gob.NewEncoder(peer).Encode(f); err != nil {
			t.Fatal(err)
		}
		var reply frame
		if err := gob.NewDecoder(peer).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	c := connect()
	expect("ready", 1)
	a := ping("alpha")
	rival := dial()
	gob.NewEncoder(rival).Encode(frame{Op: "attach"})
	var rejection frame
	if err := gob.NewDecoder(rival).Decode(&rejection); err != nil || rejection.Op != "error" {
		t.Fatal("rival not rejected")
	}
	send("new", "")
	expect("ready", 2)
	b := ping("beta")
	if f := rpc(frame{Op: "attach", TaskRef: refs[2]}); f.Op != "error" {
		t.Fatal("second client took active shell")
	}
	if f := rpc(frame{Op: "list"}); !bytes.Contains(f.Data, []byte("2 shells")) || bytes.Count(f.Data, []byte("screen")) != 1 {
		t.Fatalf("screen inherited or count wrong: %s", f.Data)
	}
	independent := dial()
	other := gob.NewEncoder(independent)
	if err := other.Encode(frame{Op: "shell", Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	var ready frame
	if err := gob.NewDecoder(independent).Decode(&ready); err != nil || ready.Op != "ready" || ready.ID == 0 {
		t.Fatalf("independent root: %v %v", ready, err)
	}
	refs[3] = ready.TaskRef
	if f := rpc(frame{Op: "switch", Source: refs[3].ID, TaskRef: refs[1]}); f.Op != "error" {
		t.Fatal("split another active domain")
	}
	if ping("concurrent") != b || a == b {
		t.Fatal("lost foreground")
	}
	send("detach", "")
	expect("ready", 1)
	independent.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		f := rpc(frame{Op: "list"})
		if !bytes.Contains(f.Data, fmt.Appendf(nil, "shell/%08x", refs[3].ID)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("temporary shell survived disconnect: %s", f.Data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ping("again") != a {
		t.Fatal("wrong foreground")
	}
	send("detach", "")
	expect("idle", 0)
	c.Close()
	c = connect()
	expect("ready", 1)
	if ping("resume") != a {
		t.Fatal("lost shell")
	}
	send("", "quit\r")
	expect("idle", 0)
	c.Close()
	c = connect()
	expect("ready", 2)
	if ping("return") != b {
		t.Fatal("lost second shell")
	}
	send("", "quit\r")
	expect("idle", 0)
	send("resize", "")
	send("prev", "")
	send("", "ignored\r")
	send("new", "")
	send("new", "")
	expect("ready", 4)
	if pid := ping("restart"); pid == a || pid == b {
		t.Fatal("expected new shell")
	}
	if f := rpc(frame{Op: "resume", TaskRef: refs[1]}); f.Op != "error" {
		t.Fatal("resumed a replacement shell")
	}
	// Commands inside a shell switch its frontend without starting another client.
	if f := rpc(frame{Op: "child", Source: active.ID}); f.Op != "ok" {
		t.Fatal(string(f.Data))
	}
	expect("ready", 5)
	for _, step := range []struct {
		request frame
		want    int
	}{

		{frame{Op: "switch", Source: refs[5].ID, TaskRef: refs[4]}, 4},
		{frame{Op: "switch", Source: refs[4].ID, TaskRef: refs[5]}, 5},
	} {
		if f := rpc(step.request); f.Op != "ok" {
			t.Fatal(string(f.Data))
		}
		expect("ready", step.want)
	}
	send("", "quit\r")
	expect("ready", 4)
	// [4] -> [6,7] -> [8]. Killing 6 must remove 7 and break 8's return.
	for i := 6; i <= 8; i++ {
		if f := rpc(frame{Op: "child", Source: active.ID, Persistent: i != 7}); f.Op != "ok" {
			t.Fatal(string(f.Data))
		}
		expect("ready", i)
	}
	if f := rpc(frame{Op: "kill", TaskRef: refs[6]}); f.Op != "ok" {
		t.Fatal(string(f.Data))
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		f := rpc(frame{Op: "list"})
		if !bytes.Contains(f.Data, fmt.Appendf(nil, "shell/%08x", refs[6].ID)) {
			if bytes.Contains(f.Data, fmt.Appendf(nil, "shell/%08x", refs[7].ID)) || !bytes.Contains(f.Data, fmt.Appendf(nil, "shell/%08x", refs[4].ID)) {
				t.Fatalf("cascade: %s", f.Data)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("kill timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ping("independent")
	send("", "quit\r")
	expect("idle", 0)
	// Losing the client reaps ordinary roots but preserves [10,11] and [12].
	send("new", "")
	expect("ready", 9)
	for i := 10; i <= 12; i++ {
		if f := rpc(frame{Op: "child", Source: active.ID, Persistent: i != 11}); f.Op != "ok" {
			t.Fatal(string(f.Data))
		}
		expect("ready", i)
	}
	c.Close()
	deadline = time.Now().Add(3 * time.Second)
	for {
		f := rpc(frame{Op: "list"})
		if bytes.Contains(f.Data, []byte("3 shells")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("disconnect: %s", f.Data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	connect()
	expect("ready", 12)
	send("", "quit\r")
	expect("ready", 11)
	send("", "quit\r")
	expect("ready", 10)
	send("", "quit\r")
	expect("idle", 0)
	send("detach", "")
	expect("detached", 0)
}

func startWorkerTest(t *testing.T, w *workspace, id TaskID) *pty.Session {
	t.Helper()
	session, err := w.newSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	home := t.TempDir()
	if _, err = session.Start(pty.Start{ID: id.String(), Home: home, Directory: home, Cols: 80, Rows: 24, Term: "xterm"}); err != nil {
		t.Fatal(err)
	}
	return session
}
func checkWorkerCrash(t *testing.T, sessions ...*pty.Session) {
	for _, s := range sessions {
		done := make(chan error, 1)
		go func() { _, err := s.Wait(io.Discard); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("worker crash reported success")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("worker crash did not unblock session")
		}
	}
}
func checkSibling(t *testing.T, a, b *pty.Session) {
	a.Close()
	defer b.Close()
	go b.Wait(io.Discard)
	if b.Inspect().PID <= 0 {
		t.Fatal("lost sibling")
	}
}
