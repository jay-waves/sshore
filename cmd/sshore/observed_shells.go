package main

import (
	"bytes"
	"encoding/binary"
	json "encoding/json/v2"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

type observedShell struct {
	Route      *directSSHRoute `json:",omitempty"`
	HostInfo   hostInfo        `json:"host_info,omitzero"`
	Host       string          `json:"host"`
	Name       string          `json:"name"`
	Instance   TaskID          `json:"instance,omitzero"`
	Owner      TaskID          `json:"owner,omitzero"`
	Foreground string          `json:"foreground,omitempty"`
	Shell      string          `json:"shell,omitempty"`
	Program    bool            `json:"program,omitempty"`
	State      string          `json:"state"`
	Pinned     bool            `json:"pinned,omitempty"`
	PinUntil   time.Time       `json:"pin_until,omitzero"`
	SeenAt     time.Time       `json:"seen_at,omitzero"`
}

type directSSHRoute struct {
	Directory string   `json:",omitempty"`
	SSH       []string `json:",omitempty"`
}

var observedShellBucket = []byte("participation-v2")

func observedShellKey(row observedShell) []byte {
	return binary.BigEndian.AppendUint32([]byte(row.Host+"\x00"), uint32(row.Instance))
}

func saveObservedShell(tx *bolt.Tx, row observedShell) error {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	bucket, err := tx.CreateBucketIfNotExists(observedShellBucket)
	if err != nil {
		return err
	}
	return bucket.Put(observedShellKey(row), data)
}

func observedShells(tx *bolt.Tx) ([]observedShell, error) {
	return readHistoryRows(tx, observedShellBucket, func(row observedShell) error {
		if row.Instance == 0 || validSSHDestination(row.Host) != nil {
			return fmt.Errorf("invalid observed shell")
		}
		return nil
	})
}

func (row observedShell) view() shellView {
	return shellView{
		HostInfo: row.HostInfo, Host: row.Host,
		Owner: row.Owner, Pinned: row.Pinned, PinUntil: row.PinUntil,
		Instance: row.Instance, Name: row.Name, State: row.State, Observed: true,
		SeenAt: row.SeenAt, Shell: row.Shell, Foreground: row.Foreground, Program: row.Program,
	}
}

// Each SSH inventory replaces the observations for that destination.
func syncObservedShells(host string, peer hostInfo, shells []shellView) error {
	return updateHistory(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(observedShellBucket)
		if err != nil {
			return err
		}
		prefix := []byte(host + "\x00")
		routes := make(map[TaskID]*directSSHRoute)
		var stale [][]byte
		cursor := bucket.Cursor()
		for key, value := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, value = cursor.Next() {
			var previous observedShell
			if err := json.Unmarshal(value, &previous); err != nil {
				return err
			}
			if sameObservedHost(previous.HostInfo, peer) {
				routes[previous.Instance] = previous.Route
				stale = append(stale, bytes.Clone(key))
			}
		}
		for _, key := range stale {
			if err := bucket.Delete(key); err != nil {
				return err
			}
		}
		now := time.Now()
		for _, view := range shells {
			if view.Instance == 0 || taskHiddenFromInventory(view.State) {
				continue
			}
			row := observedShell{
				Route:    routes[view.Instance],
				HostInfo: peer, Host: host, Name: view.Name, Instance: view.Instance,
				Owner: view.Owner, Shell: view.Shell, Foreground: view.Foreground,
				Program: view.Program, State: view.State,
				Pinned: view.Pinned, PinUntil: view.PinUntil, SeenAt: now,
			}
			if err := saveObservedShell(tx, row); err != nil {
				return err
			}
		}
		return nil
	})
}

func sameObservedHost(a, b hostInfo) bool {
	return a.User == b.User && a.Address == b.Address && a.Port == b.Port
}
