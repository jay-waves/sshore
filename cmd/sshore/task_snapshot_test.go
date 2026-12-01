package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestInventoryReadsHistoryWhileShellIsBusy(t *testing.T) {
	tasks := &daemonTasks{}
	shell, err := tasks.newShell(localShellRecord{Name: "busy-shell"}, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "state")
	row := participatingShell{
		Host: "work", Instance: newTaskUID(), Name: "remembered-shell",
		State: taskDetached, PID: 42, Attachment: newTaskUID(),
	}
	activity := &daemonActivity{tasks: tasks}
	if err := historyTransaction(root, true, func(tx *bolt.Tx) error { return observeParticipation(tx, row) }); err != nil {
		t.Fatal(err)
	}

	defer shell.session.Close()
	// Publishing a changed shell may wait for its frontend. Readers must
	// still be able to read the completed rows.
	shell.mu.Lock()
	done := make(chan struct{})
	defer func() { shell.mu.Unlock(); <-done }()
	go func() {
		defer close(done)
		tasks.inventoryChanged(shell.record.UID)
	}()
	type result struct {
		inventory
		error
	}
	read := make(chan result, 1)
	go func() {
		snapshot, err := loadInventory(root, activity.liveInventory(""))
		read <- result{snapshot, err}
	}()
	select {
	case snapshot := <-read:
		if snapshot.error != nil {
			t.Fatal(snapshot.error)
		}
		if len(snapshot.Shells) != 2 || snapshot.Shells[0].State != taskStarting {
			t.Fatalf("busy shell missing or mislabeled: %+v", snapshot.Shells)
		}
		if !snapshot.Shells[1].Observed || snapshot.Shells[1].Name != "remembered-shell" {
			t.Fatalf("published history missing: %+v", snapshot.Shells)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("inventory blocked on a task")
	}
	restarted := &daemonActivity{tasks: &daemonTasks{}}
	snapshot, err := loadInventory(root, restarted.liveInventory(""))
	if err != nil || len(snapshot.Shells) != 1 || !snapshot.Shells[0].Observed || snapshot.Shells[0].Instance != row.Instance {
		t.Fatalf("expected only the saved remote observation after restart: %+v, %v", snapshot.Shells, err)
	}
}

func TestInventoryProbeSkipsDaemonBeforeEndpointPublication(t *testing.T) {
	dir := t.TempDir()
	owner, err := tryPrivateFileLock(filepath.Join(dir, "owner.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	// An account can already own the lock while loading its history.
	if _, err := ownedDaemonRecord(dir, 0); !os.IsNotExist(err) {
		t.Fatalf("unpublished daemon endpoint: %v", err)
	}
}

func TestDaemonRecordAllowsOlderLocatorForInstallation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.json")
	r := localShellRecord{Name: "daemon", Address: "127.0.0.1:1234", Token: strings.Repeat("a", 64), Version: "0.10.0"}
	if r.Version == version {
		r.Version = "0.9.0"
	}
	if err := writeStateJSON(path, r); err != nil {
		t.Fatal(err)
	}
	if got, err := readDaemonRecord(path); err != nil || got.Version != r.Version {
		t.Fatalf("installed daemon could not be identified: %+v, %v", got, err)
	}
	r.Version = version
	if err := writeStateJSON(path, r); err != nil {
		t.Fatal(err)
	}
	if _, err := readDaemonRecord(path); err == nil {
		t.Fatal("accepted a current daemon without an ID")
	}
}

func TestParticipationForgetAndStaleAttachment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	row := participatingShell{Host: "work", Instance: newTaskUID(), Name: "shell-name", State: taskActive, PID: 42, Attachment: newTaskUID()}
	dir, err := prepareStateDir(root, "connections")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStateJSON(filepath.Join(dir, "participation.json"), []participatingShell{row}); err != nil {
		t.Fatal(err)
	}
	if rows, err := testParticipationRows(root); err != nil || len(rows) != 0 {
		t.Fatalf("expected empty database with legacy JSON present: %+v, %v", rows, err)
	}
	if err := historyTransaction(root, true, func(tx *bolt.Tx) error { return observeParticipation(tx, row) }); err != nil {
		t.Fatal(err)
	}
	stale := row
	stale.Attachment = newTaskUID()
	stale.State = taskDetached
	if err := historyTransaction(root, true, func(tx *bolt.Tx) error {
		return setParticipationState(tx, stale)
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := testParticipationRows(root)
	if err != nil || len(rows) != 1 || rows[0].State != taskActive {
		t.Fatalf("stale attachment changed history: %+v, %v", rows, err)
	}
	if err := historyTransaction(root, true, func(tx *bolt.Tx) error { return forgetParticipation(tx, row.Host, row.Instance) }); err != nil {
		t.Fatal(err)
	}
	rows, err = testParticipationRows(root)
	if err != nil || len(rows) != 0 {
		t.Fatalf("forgotten observation returned after restart: %+v, %v", rows, err)
	}
}

func TestUnavailableInventoryReportsDatabaseFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	dir, err := prepareStateDir(root, "connections")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStateFile(filepath.Join(dir, "participation.db"), []byte("invalid database")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadInventory(root, emptyInventory()); err == nil {
		t.Fatal("inventory reported success with an invalid database")
	}
}

func testParticipationRows(root string) (rows []participatingShell, err error) {
	err = historyTransaction(root, false, func(tx *bolt.Tx) error {
		rows, err = participatingShells(tx)
		return err
	})
	return
}

func TestMergeInventoryPrefersLiveShellByInstance(t *testing.T) {
	live := shellView{Name: "work", Instance: "current", State: taskActive}
	got := mergeInventory(inventory{Shells: []shellView{live}}, []participatingShell{
		{Name: "work", Instance: "current", State: taskDetached},
		{Name: "work", Instance: "other", State: taskDetached},
	})
	other := shellView{Name: "work", Instance: "other", State: taskDetached, Observed: true}
	if len(got.Shells) != 2 || !slices.Contains(got.Shells, live) || !slices.Contains(got.Shells, other) {
		t.Fatalf("merged shells: %+v", got.Shells)
	}
}
