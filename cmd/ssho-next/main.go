// ssho-next runs one local workspace per daemon. Ctrl+B n creates a shell,
// Ctrl+B p cycles back, Ctrl+B d detaches, Ctrl+B Ctrl+B sends the prefix.
package main

import (
	"bufio"
	"context"

	"encoding/gob"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"

	"path/filepath"

	"strconv"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/account"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 1 && args[0] == "daemon":
		return daemon(false)
	case len(args) == 1 && args[0] == "daemon-child":
		if err := daemon(true); err != nil {
			fmt.Println(err)
			return err
		}
		return nil
	case len(args) == 1 && args[0] == "endpoint":
		return reportEndpoint()
	case len(args) >= 2 && args[0] == "ssh":
		path := ""
		options := args[2:]
		if len(options) > 0 && !strings.HasPrefix(options[0], "-") {
			path, options = options[0], options[1:]
		}
		return remote(args[1], path, options)
	}
	var f frame
	dir, err := stateDir()
	if err != nil {
		return err
	}
	path := ""
	switch {
	case len(args) == 0:
		f.Op = "attach"
	case len(args) == 1 && (args[0] == "sh" || args[0] == "shell" || args[0] == "screen"):
		f.Op = args[0]
	case len(args) == 2 && (args[0] == "a" || args[0] == "attach"):
		f.Op = "attach"
		if filepath.IsAbs(args[1]) {
			path = args[1]
		} else {
			f.ID, err = parseID(args[1])
		}
	case len(args) == 1 && (args[0] == "pslist" || args[0] == "pstree"):
		f.Op = "list"
	case (len(args) == 1 || len(args) == 3 && args[1] == "--ttl") && args[0] == "detach":
		f.Op = "pin"
		f.ID, err = parseID(os.Getenv("SSHO_ID"))
		if err == nil && len(args) == 3 {
			f.TTL, err = time.ParseDuration(args[2])
			if f.TTL <= 0 {
				return fmt.Errorf("expected positive duration")
			}
		}
	case len(args) == 2 && args[0] == "kill":
		if args[1] == "--all" {
			f.Op = "shutdown"
		} else {
			f.Op = "kill"
			f.ID, err = parseID(args[1])
		}
	default:
		return fmt.Errorf("usage: ssho-next daemon | shell | screen | attach ID|FILE | ssh HOST [FILE] [SSH options] | pslist | detach [--ttl TIME] | kill ID|--all")
	}
	if err != nil {
		return err
	}
	if id := os.Getenv("SSHO_ID"); id != "" {
		switch f.Op {
		case "shell", "sh", "screen":
			f.Persistent = f.Op == "screen"
			f.Op = "child"
		case "attach":
			if f.ID != 0 {
				f.Op = "switch"
			}
		}
		if f.Op == "child" || f.Op == "switch" {
			f.Source, err = parseID(id)
			if err != nil {
				return err
			}
		}
	}
	var file []byte
	if path != "" {
		file, err = os.ReadFile(path)
	} else {
		create := f.Op == "shell" || f.Op == "sh" || f.Op == "screen" || f.Op == "attach" && f.ID == 0
		file, err = localEndpoint(dir, create)
		if err == nil && (create || f.Op == "child" || f.Op == "attach") {
			f.Directory, err = os.Getwd()
			f.Env = os.Environ()
		}
	}
	if os.IsNotExist(err) && (f.Op == "shutdown" || f.Op == "list") {
		fmt.Println("No account daemon is running.")
		return nil
	}
	if err != nil {
		return err
	}
	if f.Op == "shutdown" {
		fmt.Fprint(os.Stderr, "Stop all shells? [y/N] ")
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.TrimSpace(answer); a != "y" && a != "kill" {
			return nil
		}
	}
	return connect(file, (&net.Dialer{}).DialContext, &f)
}

func parseID(raw string) (uint32, error) {
	id, err := strconv.ParseUint(strings.TrimPrefix(raw, "shell/"), 16, 32)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("invalid shell ID %q", raw)
	}
	return uint32(id), nil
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
	case "list", "child", "switch", "pin", "kill", "shutdown":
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
