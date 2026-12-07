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
