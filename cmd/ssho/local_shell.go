package main

import (
	"context"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

func readDaemon(path string) (Daemon, error) {
	var r Daemon
	f, err := openPrivateReadOnly(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	err = json.UnmarshalRead(io.LimitReader(f, 16*1024), &r)
	if err != nil {
		return r, err
	}
	token, tokenErr := hex.DecodeString(r.Token)
	if !validDaemonAddress(r.ControlAddress) || !validDaemonAddress(r.DataAddress) || tokenErr != nil || len(token) != 32 ||
		!validOpaqueUID(r.UID) {
		return r, fmt.Errorf("invalid daemon record: %s", path)
	}
	return r, nil
}

// Authenticate before sending any shell commands. Each exchange is bounded;
// callers clear the deadline only when they take ownership of the connection.
func dialDaemonStream(ctx context.Context, r DaemonEndpoint, deadline time.Time, kind daemonDataKind, input any) (net.Conn, error) {
	if !validDaemonAddress(r.DataAddress) {
		return nil, fmt.Errorf("invalid daemon data endpoint")
	}
	if err := checkPeerProtocol(r.ProtocolVersion, "local shell"); err != nil {
		return nil, err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, os.ErrDeadlineExceeded
	}
	c, err := (&net.Dialer{Timeout: min(time.Second, remaining)}).DialContext(ctx, "tcp", r.DataAddress)
	if err != nil {
		return nil, fmt.Errorf("local daemon unavailable: %w", err)
	}
	_ = c.SetDeadline(deadline)
	return openDaemonData(ctx, c, r, kind, input)
}
