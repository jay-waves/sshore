//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

func TestAccountMountLease(t *testing.T) {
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
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAccountMountLease$", "--")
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
	before := activity.tasks.shutdownPlan(activity.record)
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
	if err := activity.tasks.shutdown(activity.record, before); !errors.Is(err, errShutdownChanged) {
		t.Fatalf("shutdown accepted a stale plan after mount registration: %v", err)
	}
	rows := activity.liveInventory("", false).Resources
	if len(rows) != 1 || !rows[0].Peer || rows[0].UID != peer.UID || rows[0].Detail != peer.Detail || rows[0].ReadOnly {
		t.Fatalf("incoming mount inventory: %+v", rows)
	}
	stopped := make(chan []string, 1)
	go func() { results, _ := activity.tasks.stopTaskBatch([]TaskID{peer.UID}); stopped <- results }()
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
	if reply := <-stopped; len(reply) != 1 || reply[0] != "" {
		t.Fatalf("stop failed: %+v", reply)
	}
	if activity.tasks.lookupNumber(peer.UID) != nil {
		t.Fatal("mount still registered after worker exit")
	}
}

func TestAccountPeerLeaseFailover(t *testing.T) {
	firstServer, firstClient := net.Pipe()
	defer firstServer.Close()
	defer firstClient.Close()
	secondServer, secondClient := net.Pipe()
	defer secondServer.Close()
	defer secondClient.Close()
	newestServer, newestClient := net.Pipe()
	defer newestServer.Close()
	defer newestClient.Close()

	tasks := daemonTasks{entries: make(map[TaskID]daemonTask)}
	peer := PeerTask{AccountID: "peer-account", UID: 42, ProtocolVersion: protocolVersion, Kind: "mount"}
	task, first, err := tasks.registerPeer(peer, firstServer)
	if err != nil {
		t.Fatal(err)
	}
	current, second, err := tasks.registerPeer(peer, secondServer)
	if err != nil || current != task {
		t.Fatalf("same peer task was not reused: %v", err)
	}
	current, newest, err := tasks.registerPeer(peer, newestServer)
	if err != nil || current != task {
		t.Fatalf("same peer task was not reused: %v", err)
	}
	_ = newestClient.Close()
	tasks.finishPeerLease(task, newest)

	stopped := make(chan error, 1)
	go func() { stopped <- task.stopTask() }()
	received := make(chan error, 2)
	for _, active := range []struct {
		client net.Conn
		lease  *peerLease
	}{{firstClient, first}, {secondClient, second}} {
		go func(client net.Conn, lease *peerLease) {
			_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
			request, err := readMessage(client)
			if err == nil && request.Type != "stop" {
				err = fmt.Errorf("active lease received %q", request.Type)
			}
			_ = client.Close()
			tasks.finishPeerLease(task, lease)
			received <- err
		}(active.client, active.lease)
	}
	for range 2 {
		if err := <-received; err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer task did not finish after its last lease closed")
	}
	if tasks.lookupNumber(peer.UID) != nil {
		t.Fatal("peer task remained registered after its last lease closed")
	}
}

func TestAccountHistoryReload(t *testing.T) {
	root := t.TempDir()
	var h historyStore
	for id := TaskID(1); id <= 160; id++ {
		h.observe(Shell{Instance: id, Host: "other"})
	}
	shell := Shell{Instance: 17, Host: "node", Route: &Connection{Host: "node"}}
	h.observe(shell)
	shell.Route = nil
	shell.ProgramLine, shell.Directory = "private command", "/private"
	h.refresh(hostShells{Host: "node", Shells: []Shell{shell}})
	if err := h.save(root); err != nil {
		t.Fatal(err)
	}
	var saved History
	if err := saved.load(root); err != nil {
		t.Fatal(err)
	}
	if len(saved.Observed) != 128 || saved.Observed[127].Instance != 34 {
		t.Fatal("history did not retain the newest 128 shells")
	}
	if first := saved.Observed[0]; first.Instance != shell.Instance || first.Route == nil || first.ProgramLine != "" || first.Directory != "" {
		t.Fatalf("unexpected shell after refresh: %+v", first)
	}
}
