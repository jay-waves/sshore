package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/jay-waves/sshore/internal/mnt/sftp"
	"github.com/pkg/sftp/v2/localfs"
)

func runRemoteService(args []string) error {
	if len(args) != 0 {
		return usage("invalid remote service request")
	}
	if err := writeFull(os.Stdout, []byte{remoteServiceHelloV1}); err != nil {
		return err
	}
	if err := writeControlJSON(os.Stdout, remoteServiceHello{
		Release: version, Host: hostInfo{Hostname: localHostname()},
	}); err != nil {
		return err
	}
	var req remoteServiceRequest
	if err := readControlJSON(os.Stdin, &req, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("invalid remote service request: %w", err)
	}
	if err := checkPeerVersion(req.Release, "client"); err != nil {
		_ = writeMessage(os.Stdout, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
		return err
	}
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
	case "stats":
		stats, err := collectHostStats(context.Background())
		if err != nil {
			return err
		}
		return writeControlJSON(os.Stdout, stats)
	case "tun-agent":
		return serveTunAgent(agentStdio(), req.Peer)
	case "tcp-dial":
		return serveGuestDial(req.Dial)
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
