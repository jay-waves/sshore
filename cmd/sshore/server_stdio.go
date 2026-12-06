package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/jay-waves/sshore/internal/files/mountfs"
	"github.com/jay-waves/sshore/internal/tun/port"
	"github.com/pkg/sftp/v2/localfs"
)

func serveRemoteRequest(req remoteServiceRequest) error {
	switch req.Operation {
	case "daemon-admin":
		return serveDaemonAdmin(os.Stdin, os.Stdout, req.Mode == "reset")
	case "task-stop":
		reply, err := requestTaskStops(context.Background(), req.TaskIDs)
		if err != nil {
			reply.Error = err.Error()
		}
		return writeControlJSON(os.Stdout, reply)
	case "shell-command":
		return serveShellCommand(req)
	case "shell":
		return serveRemoteShell(req.Mode, req.Name, req.Instance.String(), req.Directory)
	case "mount-export":
		return serveMountExport(req.Mount)
	case "mount-agent":
		account, _ := localMachineIdentity()
		return mountfs.Serve(agentStdio(), version, account, remoteFileHome(), nil, beginIncomingMountTask)
	case "listeners":
		rows, err := port.ReadListenerSnapshot(context.Background())
		if err != nil {
			return err
		}
		return writeControlJSON(os.Stdout, rows)
	case "forward-agent":
		return serveForwardAgent(req.Forward)
	case "network-agent":
		return serveNetworkAgent(agentStdio())
	}
	return usage("unknown remote service operation")
}

type stdioPipe struct {
	io.ReadCloser
	io.WriteCloser
	once sync.Once
}

func (p *stdioPipe) Close() error {
	p.once.Do(func() {
		_ = p.ReadCloser.Close()
		_ = p.WriteCloser.Close()
	})
	return nil
}

func agentStdio() *stdioPipe {
	return &stdioPipe{ReadCloser: os.Stdin, WriteCloser: os.Stdout}
}

func remoteFileHome() string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	wire, _ := localfs.EncodePath(home)
	return wire
}

func serveForwardAgent(req *port.Rule) error {
	if req == nil {
		return fmt.Errorf("invalid forward request")
	}
	if err := req.Validate(false); err != nil {
		return err
	}
	serveForward(agentStdio(), *req)
	return nil
}

func serveForward(c io.ReadWriteCloser, rule port.Rule) {
	published := false
	s, err := rule.Start(context.Background(), false, func(context.Context) (io.ReadWriteCloser, error) {
		published = true
		if err := writeMessage(c, message{Type: "resource_ready", SoftwareVersion: version}); err != nil {
			return nil, err
		}
		return c, nil
	}, func(input io.Reader) error { return watchPeerRecords(input, "forward", nil) })
	if err == nil {
		s.Wait()
	} else if !published {
		_ = writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
	}
}
