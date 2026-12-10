package wsl

import (
	"context"
	"io"
	"net"

	"github.com/xtaci/smux"
)

// Session multiplexes streams over a WslLaunch pipe.
type Session struct {
	mux *smux.Session
}

type Stream interface {
	net.Conn
	CloseWrite() error
}

func NewSession(pipe io.ReadWriteCloser, initiator bool) (*Session, error) {
	config := smux.DefaultConfig()
	config.Version = 2
	open := smux.Server
	if initiator {
		open = smux.Client
	}
	mux, err := open(pipe, config)
	if err != nil {
		return nil, err
	}
	return &Session{mux: mux}, nil
}

func (s *Session) OpenStream(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := s.mux.OpenStream()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

func (s *Session) AcceptStream() (Stream, error) {
	stream, err := s.mux.AcceptStream()
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (s *Session) Close() error { return s.mux.Close() }
