package main

import (
	"context"
	"fmt"
	"net"
	"time"
)

// Public names resolve through the account daemon's task table. Control and
// data connections select the immutable ID at the authenticated TCP endpoint.

func openHostedTransport(ctx context.Context, o options) (net.Conn, error) {
	setup, err := resolveHostedShell(o.session, o.instance.String())
	if err != nil {
		return nil, err
	}
	if setup.Target.Instance == 0 {
		return nil, fmt.Errorf("shell instance changed; refresh with ssho pslist")
	}
	return dialLocalSessionContext(ctx, setup.Daemon, setup.Target.Instance.String(), time.Now().Add(time.Second))
}

func runHostedCommand(o options) (int, error) {
	switch o.command {
	case "attach":
		return runClient(o)
	default:
		return 2, usage("unsupported hosted shell action %s", o.command)
	}
}
