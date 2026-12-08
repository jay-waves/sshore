package main

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDaemonWaitsForARPCShutdown(t *testing.T) {
	previousVersion := version
	version = "1.0.0"
	t.Cleanup(func() { version = previousVersion })
	control, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	data, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		control.Close()
		t.Fatal(err)
	}
	record := daemonRecord{daemonEndpoint: daemonEndpoint{
		ControlAddress: control.Addr().String(), DataAddress: data.Addr().String(),
		Token: strings.Repeat("a", 64), Version: version,
	}, UID: newOpaqueUID(), ManagerPID: os.Getpid()}
	activity := &daemonActivity{record: record, tasks: &daemonTasks{}}
	stopped := make(chan error, 1)
	go func() { stopped <- serveDaemon(data, control, record, activity, nil) }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var snapshot daemonSnapshot
	if err := callDaemon(ctx, record.daemonEndpoint, "Admin.Snapshot", struct{}{}, &snapshot); err != nil {
		select {
		case serveErr := <-stopped:
			t.Fatalf("daemon stopped before an RPC: %v", serveErr)
		default:
			t.Fatalf("daemon did not serve its control listener: %v", err)
		}
	}
	if snapshot.Instance != record.UID {
		t.Fatalf("snapshot instance = %q, want %q", snapshot.Instance, record.UID)
	}
	if err := callDaemon(ctx, record.daemonEndpoint, "Admin.Shutdown", snapshot, &snapshot); err != nil {
		t.Fatalf("shutdown RPC: %v", err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("daemon shutdown: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("daemon did not stop after the reviewed shutdown RPC")
	}
}

func TestDaemonDataHandsOffTheConnection(t *testing.T) {
	previousVersion := version
	version = "1.0.0"
	t.Cleanup(func() { version = previousVersion })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	record := daemonRecord{daemonEndpoint: daemonEndpoint{
		DataAddress: listener.Addr().String(), Token: strings.Repeat("a", 64), Version: version,
	}, UID: newOpaqueUID()}
	activity := &daemonActivity{record: record, tasks: &daemonTasks{}}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := listener.Accept()
		if err == nil {
			serveDaemonData(conn, record, activity)
			_ = conn.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp4", record.DataAddress)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := openDaemonData(ctx, raw, record.daemonEndpoint, dataLease, leaseRequest{})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := readMessage(stream)
	if err != nil || reply.Type != "activity_ready" {
		t.Fatalf("daemon data handoff = %q, %v", reply.Type, err)
	}
	_ = stream.Close()
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("daemon did not close the data connection")
	}
}
