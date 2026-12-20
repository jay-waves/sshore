package mountfixture

import (
	"context"
	"io"
	"os"
	"os/exec"
)

// ServeNative connects the test carrier to the export process
// while the production worker owns negotiation, watches and response framing.
func ServeNative(ctx context.Context, worker, root string, stream io.ReadWriteCloser, options ...string) error {
	defer stream.Close()
	cmd := exec.CommandContext(ctx, worker, append([]string{root}, options...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stream, stream, os.Stderr
	return cmd.Run()
}
