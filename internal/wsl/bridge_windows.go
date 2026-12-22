package wsl

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os/exec"
)

// Bridge opens independent streams over one native WSL forwarder.
type Bridge struct {
	requests io.Writer
	worker   context.Context
}

// StartBridge starts a capture command bound to the shell lifetime.
func StartBridge(ctx context.Context, cmd *exec.Cmd) (*Bridge, error) {
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		return nil, err
	}
	worker, stop := context.WithCancelCause(ctx)
	go func() { stop(cmd.Wait()) }()
	return &Bridge{requests: input, worker: worker}, nil
}

// One private callback per Yamux stream. Verify the worker before sending
// the daemon token. A closed stdin also tells capture that its parent exited.
func (b *Bridge) Dial(ctx context.Context) (net.Conn, error) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	stopWorker := context.AfterFunc(b.worker, func() { listener.Close() })
	defer stopWorker()
	var request [34]byte
	binary.BigEndian.PutUint16(request[:2], uint16(listener.Addr().(*net.TCPAddr).Port))
	rand.Read(request[2:])
	if _, err := b.requests.Write(request[:]); err != nil {
		return nil, err
	}
	conn, err := listener.AcceptTCP()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cause := context.Cause(b.worker); cause != nil {
			return nil, fmt.Errorf("WSL daemon bridge closed: %w", cause)
		}
		return nil, err
	}
	stopRead := context.AfterFunc(ctx, func() { conn.Close() })
	var proof [32]byte
	_, err = io.ReadFull(conn, proof[:])
	if !stopRead() {
		err = ctx.Err()
	}
	if err == nil && !bytes.Equal(proof[:], request[2:]) {
		err = fmt.Errorf("invalid WSL daemon bridge proof")
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
