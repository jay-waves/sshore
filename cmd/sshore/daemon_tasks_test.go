package main

import "testing"

func TestPrepareHostMountReservesIdentityBeforeReadiness(t *testing.T) {
	first := &daemonResourceTask{record: resourceRecord{UID: 1, Kind: "mount"}}
	second := &daemonResourceTask{record: resourceRecord{UID: 2, Kind: "mount"}}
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
			current := &daemonResourceTask{record: resourceRecord{UID: 1, Kind: "mount"}}
			existing := &daemonResourceTask{record: resourceRecord{
				UID: 2, Kind: "mount", PeerHostname: "node-07", HostIP: "192.0.2.7", Remote: "/home/jay",
			}}
			tasks := &daemonTasks{entries: map[TaskID]daemonTask{1: current, 2: existing}}
			if err := tasks.prepareHostMount(1, test.hostname, test.address, test.root, test.windowsPaths); err == nil || err.Error() != test.want {
				t.Fatalf("prepareHostMount() error = %v, want %q", err, test.want)
			}
		})
	}
}
