// ssho-next runs one local workspace per daemon. Ctrl+B n creates a shell,
// Ctrl+B p cycles back, Ctrl+B d detaches, Ctrl+B Ctrl+B sends the prefix.
package main

import (
	"context"
	"crypto/rand"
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
