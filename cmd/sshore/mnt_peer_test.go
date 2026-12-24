package main

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

func TestIncomingMountLease(t *testing.T) {
	// Stand in for the native worker without requiring FUSE or WinFsp.
	if os.Getenv("SSHO_TEST_MOUNT_PIPE") == "1" {
		fd, err := strconv.ParseUint(os.Args[len(os.Args)-1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		pipe := os.NewFile(uintptr(fd), "stop")
		defer pipe.Close()
		os.Stdout.WriteString("R")
		if _, err := pipe.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("expected stop pipe EOF, got %v", err)
		}
		os.Stdout.WriteString("U")
		_, _ = io.ReadFull(os.Stdin, make([]byte, 1))
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIncomingMountLease$", "--")
	cmd.Env = append(os.Environ(), "SSHO_TEST_MOUNT_PIPE=1")
	cmd.Stderr = os.Stderr
	source, input := io.Pipe()
	defer input.Close()
	output, sink := io.Pipe()
	defer output.Close()
	defer sink.Close()
	peer := PeerTask{AccountID: newOpaqueUID(), UID: 0x12340000 | TaskID(TaskMount),
		Kind: "mount", Detail: "client-host", ProtocolVersion: protocolVersion}
	activity := daemonActivity{tasks: &daemonTasks{}}
	server, client := net.Pipe()
	defer server.Close()
	go activity.serve(server, leaseRequest{Peer: &peer}, false)
	exited := make(chan error, 1)
	go func() { exited <- runChannelMount(cmd, client, source, sink) }()
	expect := func(b byte) {
		t.Helper()
		var buf [1]byte
		if _, err := io.ReadFull(output, buf[:]); err != nil || buf[0] != b {
			t.Fatalf("expected worker signal %c, got %q: %v", b, buf, err)
		}
	}
	expect('R')
	rows := activity.liveInventory("", false).Resources
	if len(rows) != 1 || !rows[0].Peer || rows[0].UID != peer.UID || rows[0].Detail != peer.Detail || rows[0].ReadOnly {
		t.Fatalf("incoming mount inventory: %+v", rows)
	}
	stopped := make(chan resourceReply, 1)
	go func() { stopped <- activity.tasks.stopTaskBatch([]TaskID{peer.UID}) }()
	expect('U')
	go io.Copy(io.Discard, output) // The test subprocess also prints PASS.
	if activity.tasks.lookupNumber(peer.UID) == nil {
		t.Fatal("lease released before unmount completed")
	}
	// Release the worker without closing the SSH input. Its exit status
	// must be available before the client closes the channel.
	if _, err := input.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("worker exit blocked on channel input")
	}
	if reply := <-stopped; reply.Error != "" || len(reply.Results) != 1 || reply.Results[0].Error != "" {
		t.Fatalf("stop failed: %+v", reply)
	}
	if activity.tasks.lookupNumber(peer.UID) != nil {
		t.Fatal("mount still registered after worker exit")
	}
}
