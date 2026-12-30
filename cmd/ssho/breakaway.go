package main

import (
	"context"
	"net"

	"github.com/jay-waves/sshore/internal/shellcmd"
)

type breakawayRequest = shellcmd.Breakaway

func runBreakaway(directory string, argv []string) (int, error) {
	req, err := shellcmd.PrepareBreakaway(directory, argv)
	if err != nil {
		return 1, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	record, err := ensureLocalDaemonContext(ctx)
	if err != nil {
		return 1, err
	}
	deadline, _ := ctx.Deadline()

	c, err := dialDaemonStream(ctx, record.DaemonEndpoint, deadline, dataBreakaway, req)
	if err != nil {
		return 1, err
	}
	defer c.Close()

	return shellcmd.ReadBreakaway(c)
}

func serveBreakaway(c net.Conn, req breakawayRequest) { req.Serve(c) }
