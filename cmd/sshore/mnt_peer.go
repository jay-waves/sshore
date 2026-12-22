package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/jay-waves/sshore/internal/sys"
)

func serveIncomingMount(peer PeerTask, input io.Reader, output, diagnostic io.Writer) error {
	if peer.Kind != "mount" || peer.UID.Kind() != TaskMount {
		return fmt.Errorf("invalid incoming mount identity")
	}
	if err := validateRemoteTask(peer); err != nil {
		return err
	}
	worker, err := nativeWorkerPath("ssho-mount")
	if err != nil {
		return err
	}
	lease, err := openActivity(context.Background(), leaseRequest{Peer: &peer})
	if err != nil {
		return err
	}
	cmd := exec.Command(worker)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, output, diagnostic
	return runLeasedMount(cmd, lease)
}

func runLeasedMount(cmd *exec.Cmd, lease net.Conn) error {
	defer lease.Close()
	reader, stop, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer stop.Close()
	sys.DetachWorker(cmd)
	handle, err := sys.InheritPipe(cmd, reader)
	if err != nil {
		return err
	}
	cmd.Args = append(cmd.Args, "--stop-pipe", strconv.FormatUint(uint64(handle), 10))
	started, done := make(chan struct{}), make(chan struct{})
	release, _, err := acceptActivityLeaseControl(context.Background(), lease, func() {
		stop.Close()
		<-started
		// A stalled SFTP handshake cannot poll the stop pipe. Bound shutdown
		// while keeping the lease until the worker has actually exited.
		select {
		case <-done:
		case <-time.After(requestTimeout):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	if err != nil {
		return err
	}
	defer release()
	defer close(done)
	err = cmd.Start()
	close(started)
	if err != nil {
		return err
	}
	return cmd.Wait()
}
