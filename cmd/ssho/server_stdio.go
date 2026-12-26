package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
)

func runDial(args []string) error {
	if len(args) == 1 {
		switch args[0] {
		case "--stdio":
			return dispatchDial(context.Background(), os.Stdin, os.Stdout, os.Stderr)
		case "--vsock":
			return serveVSock()
		}
	}
	return usage("usage: ssho dial --stdio | --vsock")
}

func dispatchDial(ctx context.Context, input io.Reader, output, diagnostic io.Writer) error {
	stream := struct {
		io.Reader
		io.Writer
	}{input, output}
	req, err := readDialRequest(stream)
	if err != nil {
		return err
	}
	switch req.Operation {
	case "shell":
		if req.Snapshot != nil || req.Argv != nil || req.Mount != nil {
			return usage("invalid shell startup frame")
		}
		return serveRemoteShell(stream, req)
	case "mount":
		if req.Mount == nil {
			return usage("missing mount registration")
		}
		return serveIncomingMount(*req.Mount, input, output, diagnostic)
	case "resolve":
		record, err := existingDaemonRecord()
		if os.IsNotExist(err) {
			return writeControlJSON(stream, daemonRecord{})
		}
		if err != nil {
			return err
		}
		return writeControlJSON(stream, record)
	case "reset":
		if req.Snapshot == nil {
			return usage("daemon reset requires an approved snapshot")
		}
		return resetRemoteState(*req.Snapshot)
	case "exec":
		return serveShellCommand(ctx, req, input, output, diagnostic)
	case "ports":
		rows, err := readLocalListeners(context.Background())
		if err != nil {
			return err
		}
		return writeControlJSON(stream, rows)
	}
	return usage("unknown remote service operation")
}

func readDialRequest(stream io.ReadWriter) (dialRequest, error) {
	var req dialRequest
	if err := writeFull(stream, []byte{dialHelloV1}); err != nil {
		return req, err
	}
	if err := writeControlJSON(stream, dialHello{
		ProtocolVersion: protocolVersion, Host: localHostInfo(),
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
