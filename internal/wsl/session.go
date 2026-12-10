package wsl

import (
	"io"

	"github.com/xtaci/smux"
)

// NewSession multiplexes streams over a WslLaunch pipe.
func NewSession(pipe io.ReadWriteCloser, initiator bool) (*smux.Session, error) {
	config := smux.DefaultConfig()
	config.Version = 2
	if initiator {
		return smux.Client(pipe, config)
	}
	return smux.Server(pipe, config)
}
