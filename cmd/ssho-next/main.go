// ssho-next runs one local workspace per daemon. Ctrl+B n creates a shell,
// Ctrl+B p cycles back, Ctrl+B d detaches, Ctrl+B Ctrl+B sends the prefix.
package main

import (
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/account"
	"github.com/jay-waves/sshore/internal/shellcmd"
)

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}

func stateDir() (string, error) {
	home, err := account.Home()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "next"), nil
}

func connect(file []byte, dial func(context.Context, string, string) (net.Conn, error), f *frame) error {
	addr, key, ok := strings.Cut(string(file), "\n")
	ip, err := netip.ParseAddrPort(addr)
	if !ok || err != nil || ip.Addr().String() != "127.0.0.1" || len(key) < 26 || len(key) > 128 {
		return fmt.Errorf("invalid endpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := dial(ctx, "tcp4", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err = io.WriteString(c, key); err != nil {
		return err
	}
	switch f.Op {
	case "breakaway":
		if err = gob.NewEncoder(c).Encode(f); err != nil {
			return err
		}
		return status(shellcmd.ReadBreakaway(c))
	case "visit", "list", "child", "switch", "pin", "kill", "shutdown":
		c.SetDeadline(time.Now().Add(5 * time.Second))
		if err = gob.NewEncoder(c).Encode(f); err != nil {
			return err
		}
		var reply frame
		if err = gob.NewDecoder(c).Decode(&reply); err != nil {
			return err
		}
		if reply.Op == "error" {
			return fmt.Errorf("%s", reply.Data)
		}
		_, err = os.Stdout.Write(reply.Data)
		return err
	}
	return attach(c, f)
}
