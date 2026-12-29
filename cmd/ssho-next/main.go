// ssho-next runs one local workspace per daemon. Ctrl+B n creates a shell,
// Ctrl+B p cycles back, Ctrl+B d detaches, Ctrl+B Ctrl+B sends the prefix.
package main

import (
	"context"
	"crypto/rand"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/term"
	xterm "golang.org/x/term"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "daemon" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		path := filepath.Join(filepath.Dir(exe), "ssho-pty")
		if runtime.GOOS == "windows" {
			path += ".exe"
		}
		worker, err := pty.Dial(path, nil, os.Stderr)
		if err != nil {
			return err
		}
		defer worker.Close()
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return err
		}
		defer l.Close()
		dir, err := os.MkdirTemp("", "ssho-next-")
		if err != nil {
			return err
		}
		defer os.Remove(dir)
		if err = sys.EnsurePrivateStatePath(dir, true); err != nil {
			return err
		}
		key := rand.Text()
		file := filepath.Join(dir, "endpoint")
		if err = os.WriteFile(file, []byte(l.Addr().String()+"\n"+key), 0600); err != nil {
			return err
		}
		defer os.Remove(file)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		context.AfterFunc(ctx, func() { l.Close() })
		fmt.Printf("%q attach %q\n", filepath.ToSlash(exe), filepath.ToSlash(file))
		return serve(l, key, worker)
	}
	if len(args) != 2 || args[0] != "attach" {
		return fmt.Errorf("usage: ssho-next daemon | attach FILE\nCtrl+B n new, p previous, d detach")
	}
	file, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	addr, key, ok := strings.Cut(string(file), "\n")
	if !ok || !strings.HasPrefix(addr, "127.0.0.1:") {
		return fmt.Errorf("invalid endpoint")
	}
	c, err := net.DialTimeout("tcp4", addr, 3*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err = io.WriteString(c, key); err != nil {
		return err
	}
	return attach(c)
}

func attach(c net.Conn) error {
	size := func(op string) frame {
		w, h, _ := xterm.GetSize(int(os.Stdout.Fd()))
		return frame{Op: op, Cols: w, Rows: h}
	}
	restore, err := term.RawConsole()
	if err != nil {
		return err
	}
	defer restore()
	enc := gob.NewEncoder(c)
	if err = enc.Encode(size("attach")); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	resize := make(chan term.ResizeEvent, 1)
	keys := make(chan []byte)
	stop, err := term.StartShellKeyboard(ctx, func(b []byte, err error) {
		if err != nil {
			c.Close()
			return
		}
		select {
		case keys <- b:
		case <-ctx.Done():
		}
	}, resize)
	if err != nil {
		cancel()
		return err
	}
	defer stop()
	defer cancel()
	go func() {
		defer c.Close()
		prefix := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-resize:
				if enc.Encode(size("resize")) != nil {
					return
				}
			case b := <-keys:
				for len(b) > 0 {
					var f frame
					if prefix {
						prefix = false
						switch b[0] {
						case 'n':
							f.Op = "new"
						case 'p':
							f.Op = "prev"
						case 'd':
							f.Op = "detach"
						default:
							f.Data = b[:1]
						}
						b = b[1:]
					} else {
						i := 0
						for i < len(b) && b[i] != 2 {
							i++
						}
						f.Data = b[:i]
						b = b[i:]
						if len(b) > 0 {
							prefix = true
							b = b[1:]
						}
						if i == 0 {
							continue
						}
					}
					if enc.Encode(f) != nil {
						return
					}
				}
			}
		}
	}()
	dec := gob.NewDecoder(c)
	for {
		var f frame
		if err := dec.Decode(&f); err != nil {
			return err
		}
		switch f.Op {
		case "ready":
			term.ResetInputModes()
			fmt.Printf("\x1b[2J\x1b[H\x1b]0;ssho-next %d\a", f.ID)
		case "exit", "detached":
			return nil
		case "error":
			fmt.Fprintln(os.Stderr, string(f.Data))
			continue
		}
		if _, err := os.Stdout.Write(f.Data); err != nil {
			return err
		}
	}
}
