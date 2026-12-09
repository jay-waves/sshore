//go:build !windows || !amd64

package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
)

type windowsTunWorker struct{}

func (*windowsTunWorker) close() error { return nil }

func (*daemonTasks) runWindowsTunWorker(context.Context, resourceConfig, *jsontext.Encoder, net.Conn, io.Writer, localDaemonRequest, *daemonResourceTask) error {
	return errors.New("elevated Windows tunnel worker is unavailable on this platform")
}

func runWindowsTunWorker([]string) (int, error) {
	return 2, errors.New("elevated Windows tunnel worker is unavailable on this platform")
}
