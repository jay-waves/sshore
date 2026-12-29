//go:build windows && integration

package main

import (
	"bufio"
	"encoding/gob"
	"fmt"
	"github.com/jay-waves/sshore/internal/pty"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("SSHO_NEXT_FIXTURE") == "1" {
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
	path := os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	if path == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
	}
	exe, _ := os.Executable()
	t.Setenv("SHELL", exe)
	t.Setenv("SSHO_NEXT_FIXTURE", "1")
	w, err := pty.Dial(filepath.Join(filepath.Dir(path), "ssho-pty.exe"), nil, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go serve(l, "test", w)
	dial := func() net.Conn {
		c, err := net.Dial("tcp4", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(8 * time.Second))
		io.WriteString(c, "test")
		return c
	}
	var active int
	var enc *gob.Encoder
	var dec *gob.Decoder
	send := func(op, data string) {
		if err := enc.Encode(frame{ID: active, Op: op, Data: []byte(data), Cols: 100, Rows: 30}); err != nil {
			t.Fatal(err)
		}
	}
	connect := func() net.Conn {
		c := dial()
		enc = gob.NewEncoder(c)
		dec = gob.NewDecoder(c)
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
			active = id
			if f.Op != op || f.ID != id {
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
	if a == b {
		t.Fatal("worker reused a shell")
	}
	send("prev", "")
	expect("ready", 1)
	if ping("again") != a {
		t.Fatal("wrong foreground")
	}
	send("detach", "")
	expect("detached", 1)
	c.Close()
	connect()
	expect("ready", 1)
	if ping("resume") != a {
		t.Fatal("lost shell")
	}
	send("", "quit\r")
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
	expect("ready", 3)
	if pid := ping("restart"); pid == a || pid == b {
		t.Fatal("expected new shell")
	}
	send("", "quit\r")
	expect("idle", 0)
	send("detach", "")
	expect("detached", 0)
}
