//go:build integration

package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestWorkspaceIdle(t *testing.T) {
	t.Run("local", func(t *testing.T) { testWorkspaceIdle(t, false) })
	t.Run("SSH", func(t *testing.T) { testWorkspaceIdle(t, true) })
}

func testWorkspaceIdle(t *testing.T, remote bool) {
	ctx, command := windowsClient(t)
	exe := os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	args := []string{"attach"}
	cut := make(chan net.Conn, 1)
	if remote {
		identity, pub := cliIdentity(t)
		server := newSSHD(t, &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(pub.Marshal(), k.Marshal()) {
				return nil, os.ErrPermission
			}
			return nil, nil
		}}, nil)
		opts := server.options(t)
		args = append([]string{"attach", opts.Host, "-i", identity}, opts.Args...)
		data, err := os.ReadFile(filepath.Join(os.Getenv("SSHO_HOME"), "daemon", "daemon.json"))
		if err != nil {
			t.Fatal(err)
		}
		var record struct{ DataAddress string }
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		addr := record.DataAddress
		go func() {
			for i := range 3 {
				var interrupt chan net.Conn
				if i == 0 {
					interrupt = cut
				}
				if err := serveWorkspaceSSH(ctx, server, exe, addr, interrupt); err != nil {
					if ctx.Err() == nil {
						t.Errorf("SSH fixture: %v", err)
					}
					return
				}
			}
		}()
	}
	_, err := runWindowsTerminal(t, ctx, command(args...), func(send func(string), wait terminalWait) {
		id := connectedID(t, wait)
		send("remember .\r")
		wait("WIN_READY=retained")
		if !remote {
			send("\x02n")
			second := connectedID(t, wait)
			send("remember .\r")
			wait("WIN_READY=retained")
			send("\x02d")
			wait("\x1b]0;ssho: shell/" + id + "\a")
			send("\x02n")
			third := connectedID(t, wait)
			if third == second || third == id {
				t.Fatal("new shell reused detached ID")
			}
			send("exit\r")
			wait("\x1b]0;ssho: shell/" + id + "\a")
			send("\x02a")
			wait("\x1b]0;ssho: shell/" + second + "\a")
			send("recall\r")
			wait("WIN_RESUMED=retained:")
			send("exit\r")
			wait("\x1b]0;ssho: shell/" + id + "\a")
		}
		if remote {
			select {
			case c := <-cut:
				c.Close()
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			wait("Reconnecting to shell/" + id)
			if got := connectedID(t, wait); got != id {
				t.Fatalf("resumed %s instead of %s", got, id)
			}
			send("recall\r")
			wait("WIN_RESUMED=retained:")
		}
		send("\x02d")
	})
	if err != nil {
		t.Fatal(err)
	}
	client := command(args...)
	_, err = windowsTerminalSession(t, ctx, client, func(term *fixtureTerminal, send func(string), wait terminalWait) {
		connectedID(t, wait)
		send("recall\r")
		wait("WIN_RESUMED=retained:")
		send("exit\r")
		wait("New shell")
		if err := term.Resize(100, 30); err != nil {
			t.Fatal(err)
		}
		wait("New shell")
		send("\r")
		connectedID(t, wait)
		send("ping\r")
		wait("pong ")
		send("exit\r")
		wait("New shell")
		send("\x03")
	})
	if err != nil {
		t.Fatal(err)
	}
}

func serveWorkspaceSSH(ctx context.Context, s *testSSHD, exe, addr string, cut chan net.Conn) error {
	login, err := s.accept()
	if err != nil {
		return err
	}
	defer login.Close()
	for ch := range login.channels {
		switch ch.ChannelType() {
		case "session":
			stream, reqs, err := ch.Accept()
			if err != nil {
				return err
			}
			req, ok := <-reqs
			if !ok || req.Type != "exec" || !bytes.Equal(req.Payload, ssh.Marshal(struct{ Command string }{"ssho dial --stdio"})) {
				return fmt.Errorf("unexpected command")
			}
			req.Reply(true, nil)
			cmd := exec.CommandContext(ctx, exe, "dial", "--stdio")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = stream, stream, stream.Stderr()
			if err := cmd.Run(); err != nil {
				return err
			}
			stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			stream.Close()
		case "direct-tcpip":
			var dst struct {
				Host   string
				Port   uint32
				Origin string
				Source uint32
			}
			if ssh.Unmarshal(ch.ExtraData(), &dst) != nil || fmt.Sprintf("%s:%d", dst.Host, dst.Port) != addr {
				return fmt.Errorf("unexpected destination")
			}
			c, err := net.Dial("tcp4", addr)
			if err != nil {
				return err
			}
			defer c.Close()
			stream, reqs, err := ch.Accept()
			if err != nil {
				return err
			}
			defer stream.Close()
			go ssh.DiscardRequests(reqs)
			if cut != nil {
				cut <- login.raw
			}
			go func() { io.Copy(c, stream); c.Close() }()
			io.Copy(stream, c)
			return nil
		default:
			return fmt.Errorf("unexpected channel")
		}
	}
	return nil
}
