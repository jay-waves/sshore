package main

import (
	"context"
	"io"

	"github.com/jay-waves/sshore/internal/sshfront"
)

func runDial(a cliArguments) error {
	if !a.flags["--vsock"] {
		return usage("expected dial --vsock")
	}
	return sshfront.ServeVSock(endpointCommand, func(_ context.Context, in io.Reader, out, _ io.Writer) (int, error) {
		if err := reportEndpoint(in, out); err != nil {
			return 1, err
		}
		return 0, nil
	})
}
