package main

import (
	"net"
	"os"
)

func platformFlags(o *options)                { shellFlags(o) }
func (o *options) connect() (net.Conn, error) { return pipes{os.Stdin}, nil }
