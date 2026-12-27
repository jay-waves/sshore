package main

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestPrepareHostMountReservesIdentityBeforeReadiness(t *testing.T) {
	first := &daemonResourceTask{record: Resource{UID: 1, Kind: "mount"}}
	second := &daemonResourceTask{record: Resource{UID: 2, Kind: "mount"}}
	tasks := &daemonTasks{entries: map[TaskID]daemonTask{1: first, 2: second}}

	if err := tasks.prepareHostMount(1, "node-07", "192.0.2.7", "/home/jay", false); err != nil {
		t.Fatal(err)
	}
	if err := tasks.prepareHostMount(2, "node-07", "192.0.2.7", "/home/jay", false); err == nil {
		t.Fatal("second mount claimed a hostname reserved by a starting mount")
	}
}

func TestPrepareHostMountRejectsConflictingRemoteIdentity(t *testing.T) {
	for _, test := range []struct {
		name, hostname, address, root string
		windowsPaths                  bool
		want                          string
	}{
		{
			name: "same hostname on another address", hostname: "node-07", address: "192.0.2.8", root: "/home/jay",
			want: "hostname node-07 is already used by another remote host",
		},
		{
			name: "disjoint root", hostname: "node-07", address: "192.0.2.7", root: "/etc",
			want: "host name node-07 is already in use by another mount",
		},
		{
			name: "inconsistent path type", hostname: "node-07", address: "192.0.2.7", root: `C:/Users`, windowsPaths: true,
			want: "hostname node-07 reported inconsistent path types",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := &daemonResourceTask{record: Resource{UID: 1, Kind: "mount"}}
			existing := &daemonResourceTask{record: Resource{
				UID: 2, Kind: "mount", PeerHostname: "node-07", HostIP: "192.0.2.7", Remote: "/home/jay",
			}}
			tasks := &daemonTasks{entries: map[TaskID]daemonTask{1: current, 2: existing}}
			if err := tasks.prepareHostMount(1, test.hostname, test.address, test.root, test.windowsPaths); err == nil || err.Error() != test.want {
				t.Fatalf("prepareHostMount() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestPeerResourceStopUsesAnActiveLeaseAfterTheNewestCloses(t *testing.T) {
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

func TestResourceSelectionUsesUID(t *testing.T) {
	const id TaskID = 0x12345673
	tasks := daemonTasks{entries: make(map[TaskID]daemonTask)}
	task, err := tasks.registerResource(Resource{UID: id, Kind: "mount"}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := task.record
	if view.UID != id || view.Kind != "mount" {
		t.Fatalf("resource identity = (%s, %q)", view.UID, view.Kind)
	}
	selected, err := tasks.batchTasks([]TaskID{view.UID})
	if err != nil || len(selected) != 1 || selected[0] != task {
		t.Fatalf("resource could not be selected by UID: %v", err)
	}
}

func TestShutdownRejectsReplacement(t *testing.T) {
	tasks := daemonTasks{entries: map[TaskID]daemonTask{17: &shellTask{}}}
	plan := tasks.shutdownPlan(Daemon{})
	delete(tasks.entries, 17)
	tasks.entries[33] = &shellTask{}
	if _, err := tasks.beginShutdown(&plan); !errors.Is(err, errShutdownChanged) || tasks.draining {
		t.Fatalf("replacement accepted: %v", err)
	}
}

func TestPrepareHostMountReplacesNestedRoot(t *testing.T) {
	for _, windows := range []bool{false, true} {
		parent, child := "/home", "/home/jay"
		if windows {
			parent, child = "C:/Users", "c:/users/Jay"
		}
		current := &daemonResourceTask{record: Resource{UID: 1, Kind: "mount"}}
		nested := &daemonResourceTask{record: Resource{UID: 2, Kind: "mount"}, done: make(chan struct{})}
		tasks := &daemonTasks{entries: map[TaskID]daemonTask{1: current, 2: nested}}
		nested.stop = func() error { close(nested.done); return nil }
		prepare := func(id TaskID, path string) error {
			return tasks.prepareHostMount(id, "node", "192.0.2.7", path, windows)
		}
		if err := prepare(2, child); err != nil {
			t.Fatal(err)
		}
		if err := prepare(1, parent); err != nil || !nested.expired() {
			t.Fatalf("replace %s: %v", child, err)
		}
		if err := prepare(2, child); err == nil {
			t.Fatalf("nested root accepted under %s", parent)
		}
	}
}
