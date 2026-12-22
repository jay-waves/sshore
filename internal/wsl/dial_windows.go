package wsl

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
)

// The launch pipe carries only the private offer from acceptHost.
// The socket owns the guest after the caller's startup deadline expires.
type guestConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *guestConn) Close() error {
	err := c.Conn.Close()
	c.cancel()
	return err
}

func Dial(ctx context.Context, distro, command string, diagnostic io.Writer) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r, w := io.Pipe()
	defer r.Close()
	if diagnostic == nil {
		diagnostic = io.Discard
	}
	go func() {
		code, err := Run(lifetime, distro, command, strings.NewReader(""), w, diagnostic)
		if err == nil && code != 0 {
			err = fmt.Errorf("guest dial exited with status %d", code)
		}
		w.CloseWithError(err)
	}()
	stop := context.AfterFunc(ctx, func() { r.CloseWithError(ctx.Err()); cancel() })
	var offer [37 + 4 + 32 + 32]byte
	_, err := io.ReadFull(r, offer[:])
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		return nil, fmt.Errorf("read WSL offer: %w", err)
	}
	if offer[36] != '\n' {
		cancel()
		return nil, fmt.Errorf("invalid WSL VM identifier")
	}
	vm, err := guid.FromString(string(offer[:36]))
	if err != nil {
		cancel()
		return nil, err
	}
	port := binary.LittleEndian.Uint32(offer[37:41])
	socket, err := winio.Dial(ctx, &winio.HvsockAddr{VMID: vm, ServiceID: winio.VsockServiceID(port)})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connect WSL VSOCK: %w", err)
	}
	conn := &guestConn{socket, cancel}
	stop = context.AfterFunc(ctx, func() { conn.Close() })
	var proof [32]byte
	if _, err = io.ReadFull(conn, proof[:]); err == nil {
		if subtle.ConstantTimeCompare(proof[:], offer[41:73]) != 1 {
			err = os.ErrPermission
		} else {
			var n int
			n, err = conn.Write(offer[73:])
			if err == nil && n != 32 {
				err = io.ErrShortWrite
			}
		}
	}
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("authenticate WSL VSOCK: %w", err)
	}
	return conn, nil
}
