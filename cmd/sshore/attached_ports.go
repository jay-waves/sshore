package main

import (
	"context"
	"net"

	"github.com/jay-waves/sshore/internal/ports"
	"github.com/jay-waves/sshore/internal/termui"
)

// The frontend owns both panes. Only the final approved rules travel back to the host.
func pickAttachedPorts(r requestRecord) ([]operation, error) {
	host := r.Connection.Host
	const client = "attached client"
	var pick termui.PortSelection
	err := termui.RunLocalConsole(func(console *termui.LocalConsole) error {
		var err error
		pick, err = console.PickPorts(host, client, maxRequestItems, func(ctx context.Context, side string) (ports.ListenerSnapshot, error) {
			if side == client {
				return ports.ReadListenerSnapshot(ctx)
			}
			var rows ports.ListenerSnapshot
			c, err := openPortBrowserRoute(ctx, r, "listeners", r.Operations)
			if err != nil {
				return rows, err
			}
			defer c.Close()
			err = readControlJSON(c, &rows)
			return rows, err
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	ops := make([]operation, 0, len(pick.Ports))
	for _, p := range pick.Ports {
		ops = append(ops, operation{Kind: "forward", Forward: ports.Rule{LocalPort: int(p), RemotePort: int(p), UDP: pick.Protocol == "udp", Reverse: pick.Source == client}})
	}
	return ops, nil
}

func openPortBrowserRoute(ctx context.Context, r requestRecord, action string, ops []operation) (net.Conn, error) {
	req := approvedResourceRequest(r.Connection.Session, r.PID, r.ID, ops[0])
	req.Action, req.Operations = action, ops
	return openIndependentResource(ctx, r.Connection, req, nil)
}

func approvePickedPorts(r requestRecord, selection approvedOperation) error {
	ops := make([]operation, 0, len(selection.configs))
	for _, cfg := range selection.configs {
		ops = append(ops, operation{Kind: "forward", Forward: cfg.Forward.Rule})
	}
	c, err := openPortBrowserRoute(context.Background(), r, "select-ports", ops)
	if err != nil {
		return err
	}
	return c.Close()
}
