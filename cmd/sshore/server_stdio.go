package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"sync"
)

// The fixed ssho-shell endpoint owns the operation. Only startup data crosses stdin.
func runShellStdio() error {
	stream := agentStdio()
	req, err := readRemoteServiceRequest(stream)
	if err != nil {
		return err
	}
	if req.Operation != "" || req.Snapshot != nil || req.Argv != nil {
		return usage("invalid shell startup frame")
	}
	return serveRemoteShell(stream, req)
}

func runRemoteService(args []string) error {
	if len(args) == 1 && args[0] == "mount" {
		return serveIncomingMount()
	}
	if len(args) != 0 {
		return usage("invalid remote service request")
	}
	stream := agentStdio()
	req, err := readRemoteServiceRequest(stream)
	if err != nil {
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
	}
	return usage("unknown remote service operation")
}

func readRemoteServiceRequest(stream io.ReadWriter) (remoteServiceRequest, error) {
	var req remoteServiceRequest
	if err := writeFull(stream, []byte{remoteServiceHelloV1}); err != nil {
		return req, err
	}
	if err := writeControlJSON(stream, remoteServiceHello{
		ProtocolVersion: protocolVersion, Host: hostInfo{Hostname: localHostname()},
	}); err != nil {
		return req, err
	}
	if err := readControlJSON(stream, &req, json.RejectUnknownMembers(true)); err != nil {
		return req, fmt.Errorf("invalid remote service request: %w", err)
	}
	if err := checkPeerProtocol(req.ProtocolVersion, "client"); err != nil {
		_ = writeMessage(stream, message{Type: "fatal", ProtocolVersion: protocolVersion, Error: err.Error()})
		return req, err
	}
	return req, nil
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
