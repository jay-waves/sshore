//go:build windows

package wsl

import (
	"context"
	"io"
	"net"
	"sync"
)

// Transport owns one WslLaunch process and its optional multiplexed session.
type Transport struct {
	io.ReadWriter
	process *Command
	session *Session
	close   func() error
}

// StartTransport runs setup on stdio, or on the first stream when multiplexed.
// Once setup succeeds, the caller owns the transport.
func StartTransport(ctx context.Context, distro, command string, multiplex bool, stderr io.Writer, setup func(io.ReadWriter) error) (*Transport, error) {
	process, err := Start(distro, command)
	if err != nil {
		return nil, err
	}
	pipe := &processPipe{ReadCloser: process.Stdout, WriteCloser: process.Stdin}
	t := &Transport{ReadWriter: pipe, process: process}
	t.close = sync.OnceValue(func() error {
		if t.session != nil {
			_ = t.session.Close()
		}
		return process.Close()
	})
	go func() { _, _ = io.Copy(stderr, process.Stderr) }()
	stop := context.AfterFunc(ctx, func() { _ = pipe.Close() })
	defer stop()
	if multiplex {
		t.session, err = NewSession(pipe, true)
		if err == nil {
			t.ReadWriter, err = t.session.OpenStream(ctx)
		}
	}
	if err == nil {
		err = setup(t)
	}
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		_ = t.CloseAndWait()
		return nil, err
	}
	return t, nil
}

func (t *Transport) OpenStream(ctx context.Context) (net.Conn, error) {
	if t.session == nil {
		return nil, io.ErrClosedPipe
	}
	return t.session.OpenStream(ctx)
}

func (t *Transport) CloseAndWait() error { return t.close() }

func (t *Transport) Wait() error {
	_, err := t.process.Wait()
	return err
}

type processPipe struct {
	io.ReadCloser
	io.WriteCloser
}

func (p *processPipe) Close() error {
	_ = p.ReadCloser.Close()
	return p.WriteCloser.Close()
}
