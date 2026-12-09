//go:build !linux && (!windows || !amd64)

package main

import (
	"context"
	"encoding/json/jsontext"
	"io"
	"net"
)

const forwardTunSupported = false

type tunWorkerState struct{}

func (*daemonTasks) closeNetwork() {}

func runTunWorker([]string) (int, error) {
	return 2, usage("tunnel worker is supported on Linux and Windows amd64")
}

func launchForwardTun(resourceConfig) (ResourceRecord, error) {
	return ResourceRecord{}, usage("tunnel is supported on Linux and Windows amd64")
}

func (*daemonTasks) runForwardTun(context.Context, resourceConfig, *jsontext.Encoder, net.Conn, io.Writer, localDaemonRequest, *daemonResourceTask) error {
	return usage("tunnel is supported on Linux and Windows amd64")
}
