package main

import (
	"flag"
	"net"
	"os"

	"github.com/jay-waves/sshore/cmd/ssho-pty/internal/terminal"
	"github.com/jay-waves/sshore/internal/sys"
)

func platformFlags(o *options) {
	flag.BoolVar(&o.vsock, "vsock", false, "Accept a WSL host connection")
	shellFlags(o)
}
func (o *options) connect() (net.Conn, error) {
	parent, err := terminal.DelegatedCgroup()
	if err != nil {
		return nil, err
	}
	o.defaults.TaskCgroup = parent
	if o.vsock {
		return sys.AcceptHost()
	}
	return pipes{os.Stdin}, nil
}
