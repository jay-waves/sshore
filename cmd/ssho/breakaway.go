package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/sys"
)

type breakawayRequest struct {
	Path string
	Args []string
	Dir  string
	Env  []string
}

type breakawayFrame struct {
	Data   []byte `json:",omitempty"`
	Stderr bool   `json:",omitempty"`
	Exit   int    `json:",omitempty"`
	Error  string `json:",omitempty"`
}

func runBreakaway(directory string, argv []string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	cmd, err := breakawayCommand(ctx, directory, argv)
	if err != nil {
		return 1, err
	}
	if cmd.Err != nil {
		return 1, cmd.Err
	}
	path, err := filepath.Abs(cmd.Path)
	if err != nil {
		return 1, err
	}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "SSHO", "SSHORE", "SSHO_ID", "SSHORE_ID", "SSHO_HOME", "SSHORE_HOME", "SSHO_STATE_DIR", "SSHORE_STATE_DIR", "SSHO_WORKER_KEYS":
			return true
		}
		return false
	})
	record, err := ensureLocalDaemonContext(ctx)
	if err != nil {
		return 1, err
	}
	deadline, _ := ctx.Deadline()
	req := breakawayRequest{Path: path, Args: cmd.Args[1:], Dir: cmd.Dir, Env: env}
	c, err := dialDaemonStream(ctx, record.DaemonEndpoint, deadline, dataBreakaway, req)
	if err != nil {
		return 1, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Time{})
	decoder := json.NewDecoder(c)
	for {
		var frame breakawayFrame
		if err := decoder.Decode(&frame); err != nil {
			return 1, err
		}
		if len(frame.Data) == 0 {
			if frame.Error != "" {
				return frame.Exit, errors.New(frame.Error)
			}
			return frame.Exit, nil
		}
		output := os.Stdout
		if frame.Stderr {
			output = os.Stderr
		}
		if _, err := output.Write(frame.Data); err != nil {
			return 1, err
		}
	}
}

func breakawayCommand(ctx context.Context, directory string, argv []string) (*exec.Cmd, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, usage("expected a command")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	cwd, err = sys.ResolveStartupDirectory(cwd, directory)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd, nil
}

func serveBreakaway(c net.Conn, req breakawayRequest) {
	_ = c.SetDeadline(time.Time{})
	encoder := json.NewEncoder(c)
	var mu sync.Mutex
	connected := true
	output := func(stderr bool) io.Writer {
		return breakawayWriter(func(data []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			if connected {
				connected = encoder.Encode(breakawayFrame{Data: data, Stderr: stderr}) == nil
			}
			// Losing the caller must not stop the independent program.
			return len(data), nil
		})
	}
	cmd := exec.Command(req.Path, req.Args...)
	cmd.Dir, cmd.Env = req.Dir, req.Env
	cmd.Stdout, cmd.Stderr = output(false), output(true)
	sys.DetachWorker(cmd)
	code, err := commandResult(cmd.Run())
	frame := breakawayFrame{Exit: code}
	if err != nil {
		frame.Error = err.Error()
	}
	_ = encoder.Encode(frame)
}

type breakawayWriter func([]byte) (int, error)

func (w breakawayWriter) Write(p []byte) (int, error) { return w(p) }
