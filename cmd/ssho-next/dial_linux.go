package main

import (
	"context"
	"io"

	"github.com/jay-waves/sshore/internal/shellcmd"
	"github.com/jay-waves/sshore/internal/sshfront"
)

func runDial(a cliArguments) error {
	if !a.flags["--vsock"] {
		return usage("expected dial --vsock")
	}
	return sshfront.ServeVSock(map[string]sshfront.Handler{endpointCommand: func(_ context.Context, in io.Reader, out, _ io.Writer) (int, error) {
		return shellcmd.Result(reportEndpoint(in, out))
	}, execCommand: func(ctx context.Context, in io.Reader, out, diag io.Writer) (int, error) {
		return shellcmd.Result(serveCommand(ctx, in, out, diag))
	}})
}
