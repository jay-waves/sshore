package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/jay-waves/sshore/internal/mnt/sftp"
	"github.com/pkg/sftp/v2/localfs"
)

func serveRemoteRequest(req remoteServiceRequest) error {
	switch req.Operation {
	case "daemon-endpoint":
		record, err := existingDaemonRecord()
		if os.IsNotExist(err) {
			return writeControlJSON(os.Stdout, daemonRecord{})
		}
		if err != nil {
			return err
		}
		return writeControlJSON(os.Stdout, record)
	case "daemon-reset":
		if req.Snapshot == nil {
			return usage("daemon reset requires an approved snapshot")
		}
		return resetRemoteState(*req.Snapshot)
	case "shell-command":
		return serveShellCommand(req)
	case "shell":
		return serveRemoteShell(req.Mode, req.Name, req.Instance.String(), req.Directory)
	case "mnt-export":
		return serveMntExport(req.Mount)
	case "mnt-agent":
		account, _ := localMachineIdentity()
		return sftp.Serve(agentStdio(), account, remoteFileHome(), nil, beginIncomingMountTask)
	case "listeners":
		rows, err := readLocalListeners(context.Background())
		if err != nil {
			return err
		}
		return writeControlJSON(os.Stdout, rows)
	case "tun-agent":
		return serveTunAgent(agentStdio(), req.Peer)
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
