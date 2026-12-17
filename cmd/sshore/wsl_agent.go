package main

import (
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/jay-waves/sshore/internal/wsl"
)

const wslAgentMode = "wsl-agent"

func serveWSLAgent(pipe io.ReadWriteCloser) error {
	mux, err := wsl.NewSession(pipe, false)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	req, err := readRemoteServiceRequest(control)
	if err != nil {
		return err
	}
	if req.Operation != "shell" {
		return usage("WSL agent requires shell setup")
	}
	setup, err := serveRemoteShell(control, req)
	_ = control.Close()
	if err != nil {
		return err
	}
	address := setup.Daemon.DataAddress
	if !validDaemonDataAddress(address) {
		return fmt.Errorf("invalid WSL daemon endpoint")
	}
	for {
		stream, err := mux.AcceptStream()
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
			return nil
		}
		if err != nil {
			return err
		}
		go func() {
			defer stream.Close()
			conn, err := net.DialTimeout("tcp4", address, requestTimeout)
			if err != nil {
				return
			}
			defer conn.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = io.Copy(conn, stream)
				_ = conn.(*net.TCPConn).CloseWrite()
			}()
			_, _ = io.Copy(stream, conn)
			_ = stream.CloseWrite()
			<-done
		}()
	}
}
