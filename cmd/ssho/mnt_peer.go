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
	cmd.Stderr = diagnostic
	if _, direct := input.(*os.File); direct {
		cmd.Stdin, cmd.Stdout = input, output
		return runLeasedMount(cmd, lease)
	}
	// On WSL the SSH channel stays open until dispatch returns the exit
	// status. Letting exec.Wait join its copies would deadlock on a silent
	// peer even after the native worker timed out.
	return runChannelMount(cmd, lease, input, output)
}

func runChannelMount(cmd *exec.Cmd, lease net.Conn, input io.Reader, output io.Writer) error {
	in, send, err := os.Pipe()
	if err != nil {
		lease.Close()
		return err
	}
	defer in.Close()
	defer send.Close()
	recv, out, err := os.Pipe()
	if err != nil {
		lease.Close()
		return err
	}
	defer recv.Close()
	defer out.Close()
	cmd.Stdin, cmd.Stdout = in, out
	go func() {
		io.Copy(send, input)
		send.Close()
	}()
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(output, recv)
		recv.Close()
		drained <- err
	}()
	if err := runLeasedMount(cmd, lease); err != nil {
		return err
	}
	out.Close()
	select {
	case err := <-drained:
		return err
	case <-time.After(requestTimeout):
		return fmt.Errorf("mount channel did not drain")
	}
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
		// Keep the lease through worker shutdown, including filesystem teardown.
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
