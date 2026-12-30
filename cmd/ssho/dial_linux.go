package main

import (
	"context"
	"io"

	"github.com/jay-waves/sshore/internal/sshfront"
)

func serveVSock() error {
	return sshfront.ServeVSock(dialCommand, func(ctx context.Context, in io.Reader, out, diag io.Writer) (int, error) {
		return commandResult(dispatchDial(ctx, in, out, diag))
	})
}
