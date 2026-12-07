package main

import (
	"context"
	"fmt"
	"os"

	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/tun"
)

// runRemoteMountApproval lets an attached remote shell ask the local client to mount
// the shell's current directory. The existing mount approval flow chooses the
// local mountpoint and owns the exported filesystem task.
func runRemoteMountApproval(parsed cliArguments) (int, error) {
	if len(parsed.operands) != 1 || parsed.operand(0) != "::" {
		return 2, usage("usage: ssho mount ::")
	}
	if !currentShell().Hosted {
		return 2, usage("mount :: is available from an attached remote shell")
	}
	if len(parsed.ssh) != 0 || len(parsed.values) != 0 {
		return 2, usage("mount :: does not accept options")
	}

	request := parsed
	request.operands = []string{":.", "::"}
	op, err := remoteMountRequest(request)
	if err != nil {
		return 2, err
	}
	op.Path, err = sys.Abs(op.Path)
	if err != nil {
		return 1, err
	}
	info, err := os.Stat(op.Path)
	if err != nil {
		return 1, err
	}
	if !info.IsDir() {
		return 1, fmt.Errorf("mount source must be a directory")
	}
	return requestMountApproval(op)
}

func runRemoteNetworkApproval(protocol string) (int, error) {
	if !currentShell().Hosted {
		return 2, usage("tunnel :: is available from an attached remote shell")
	}
	if protocol != "tcp" && protocol != "udp" {
		return 2, usage("tunnel protocol must be tcp or udp")
	}
	worker, workerID, err := startLinuxNetworkWorker()
	if err != nil {
		return 1, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan struct {
		message message
		err     error
	}, 1)
	go func() {
		result, err := requestApprovalResult(ctx, operation{
			Kind: "network", Protocol: protocol, VirtualIP: tun.ReverseAddress, WorkerID: workerID,
		})
		resultCh <- struct {
			message message
			err     error
		}{result, err}
	}()
	outcome := <-resultCh
	if outcome.err != nil {
		worker.stop()
		return 1, outcome.err
	}
	if outcome.message.Code != 0 {
		worker.stop()
		return 1, fmt.Errorf("reverse tunnel was not started")
	}
	if err := probeLinuxNetworkWorker(); err != nil {
		worker.stop()
		return 1, fmt.Errorf("reverse tunnel worker exited during startup: %w", err)
	}
	worker.detach()
	fmt.Fprintln(os.Stdout, tun.ReverseAddress)
	return 0, nil
}
