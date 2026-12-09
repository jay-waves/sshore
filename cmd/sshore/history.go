package main

import (
	"cmp"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	bolt "go.etcd.io/bbolt"
)

const historyLock = "history.lock"

func historyLockPath() (string, error) {
	dir, err := daemonDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, historyLock), nil
}

// historyTransaction opens the account database only for the supplied transaction.
// The separate lock coordinates opening the database with removal by reset.
func historyTransaction(root string, write bool, run func(*bolt.Tx) error) error {
	return stateDBTransaction(root, filepath.Join("connections", "participation.db"), write, run)
}

// A read of a missing database succeeds without invoking run.
func stateDBTransaction(root, file string, write bool, run func(*bolt.Tx) error) error {
	path := filepath.Join(root, file)
	subdir := filepath.Dir(file)
	if !write {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err := sys.CheckPrivateStatePath(root, true); err != nil {
			return err
		}
	} else if _, err := prepareStateDir(root, ""); err != nil {
		return err
	}
	lockPath, err := historyLockPath()
	if err != nil {
		return err
	}
	lock, err := acquireStateFileLock(lockPath, !write)
	if err != nil {
		return err
	}
	defer lock.Close()
	if write {
		if _, err := prepareStateDir(root, subdir); err != nil {
			return err
		}
	} else {
		if err := sys.CheckPrivateStatePath(filepath.Dir(path), true); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{
		ReadOnly: !write, Timeout: time.Second, OpenFile: openHistoryFile,
	})
	if !write && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open state database: %w", err)
	}
	defer db.Close()
	if write {
		return db.Update(run)
	}
	return db.View(run)
}

func openHistoryFile(path string, flags int, mode os.FileMode) (*os.File, error) {
	if flags&(os.O_RDWR|os.O_WRONLY|os.O_CREATE) == 0 {
		return openPrivateReadOnly(path)
	}
	err := sys.EnsurePrivateStatePath(path, false)
	if err == nil {
		return os.OpenFile(path, flags&^os.O_CREATE, mode)
	}
	if flags&os.O_CREATE == 0 || !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.OpenFile(path, flags|os.O_EXCL, mode)
	if err != nil {
		return nil, err
	}
	if err := sys.EnsurePrivateStatePath(path, false); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func updateHistory(run func(*bolt.Tx) error) error {
	root, err := statePath("")
	if err != nil {
		return err
	}
	return historyTransaction(root, true, run)
}

// A read of a missing key leaves dst untouched.
func readBucketJSON(bucket *bolt.Bucket, key []byte, dst any) (bool, error) {
	if bucket == nil {
		return false, nil
	}
	data := bucket.Get(key)
	if data == nil {
		return false, nil
	}
	return true, json.Unmarshal(data, dst)
}

func readHistoryRows[T any](tx *bolt.Tx, name []byte, validate func(T) error) ([]T, error) {
	bucket := tx.Bucket(name)
	if bucket == nil {
		return nil, nil
	}
	var rows []T
	cursor := bucket.Cursor()
	for key, data := cursor.Last(); key != nil; key, data = cursor.Prev() {
		var row T
		if err := json.Unmarshal(data, &row); err != nil {
			return nil, err
		}
		if err := validate(row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func accountHistoryRows[T any](name []byte, validate func(T) error) (rows []T, err error) {
	root, err := statePath("")
	if err != nil {
		return nil, err
	}
	err = historyTransaction(root, false, func(tx *bolt.Tx) error {
		rows, err = readHistoryRows(tx, name, validate)
		return err
	})
	return rows, err
}

var (
	connectionBucket = []byte("recent-connections-v2")
	attachmentBucket = []byte("remote-detach-order-v3")
)

const recentHistoryLimit = 32

// Scan newest first. On promotion, reserve one slot by evicting the oldest
// row if the bounded history contains no match.
func pruneRecent[T any](bucket *bolt.Bucket, keep int, match func(T) bool) error {
	if bucket == nil {
		return nil
	}
	cursor := bucket.Cursor()
	for key, data := cursor.Last(); key != nil; key, data = cursor.Prev() {
		var row T
		if err := json.Unmarshal(data, &row); err != nil {
			return err
		}
		if match(row) || keep == 0 {
			return cursor.Delete()
		}
		keep--
	}
	return nil
}

func promoteRecent[T any](tx *bolt.Tx, name []byte, row T, same func(T) bool) error {
	bucket, err := tx.CreateBucketIfNotExists(name)
	if err != nil {
		return err
	}
	if err := pruneRecent(bucket, recentHistoryLimit-1, same); err != nil {
		return err
	}
	seq, err := bucket.NextSequence()
	if err != nil {
		return err
	}
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return bucket.Put(binary.BigEndian.AppendUint64(nil, seq), data)
}

func removeRecentDetach(tx *bolt.Tx, ref TaskRef) error {
	return pruneRecent(tx.Bucket(attachmentBucket), recentHistoryLimit, func(row recentAttachment) bool {
		return row == ref
	})
}

func rememberShellExit(o options) error {
	if o.local || o.instance == 0 {
		return nil
	}
	return updateHistory(func(tx *bolt.Tx) error {
		if err := removeRecentDetach(tx, TaskRef{Host: o.host, ID: o.instance}); err != nil {
			return err
		}
		if bucket := tx.Bucket(observedShellBucket); bucket != nil {
			return bucket.Delete(observedShellKey(observedShell{Host: o.host, Instance: o.instance}))
		}
		return nil
	})
}

func rememberRecentDetach(o options) error {
	if o.local || o.instance == 0 {
		return nil
	}
	return updateHistory(func(tx *bolt.Tx) error {
		ref := TaskRef{Host: o.host, ID: o.instance}
		return promoteRecent(tx, attachmentBucket, ref, func(previous recentAttachment) bool {
			return previous == ref
		})
	})
}

type recentConnection struct {
	Hosted                   bool              `json:",omitempty"`
	Parent                   *recentConnection `json:",omitempty"`
	RouteToken               string            `json:",omitempty"`
	Instance                 TaskID            `json:",omitzero"`
	Host, Session, Directory string
	SSH                      []string
}

func (r recentConnection) viaShell() bool { return r.Hosted || r.Parent != nil }

const maxConnectionHops = 64

func validateRecentConnection(r recentConnection) error {
	for depth, hop := 0, &r; hop != nil; depth, hop = depth+1, hop.Parent {
		if depth >= maxConnectionHops {
			return fmt.Errorf("too many connection hops")
		}
		if hop.Hosted && (hop.Host != "local" || hop.Instance == 0 || len(hop.SSH) != 0 || hop.Parent != nil) {
			return fmt.Errorf("invalid hosted shell connection")
		}
		if hop.Parent != nil {
			token := hop.RouteToken
			if len(token) != 64 || strings.Trim(token, "0123456789abcdef") != "" || hop.Instance == 0 || hop.Parent.Instance == 0 {
				return fmt.Errorf("invalid saved shell route")
			}
		} else if hop.RouteToken != "" {
			return fmt.Errorf("shell route parent missing")
		}
		if validSSHDestination(hop.Host) != nil || hop.Session != "" && validSession(hop.Session) != nil || hop.Session == "" && hop.Instance == 0 {
			return fmt.Errorf("invalid recent connection")
		}
		if hop.Directory != "" && !filepath.IsAbs(hop.Directory) {
			return fmt.Errorf("invalid recent connection directory")
		}
		if len(hop.SSH) > 0 {
			if err := sshio.ValidateArgs(hop.SSH); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateShellHistoryConnection(record recentConnection) error {
	if record.viaShell() {
		return fmt.Errorf("shell history must use a direct SSH connection")
	}
	return validateRecentConnection(record)
}

type recentAttachment = TaskRef

func validateRecentAttachment(row recentAttachment) error {
	if row.ID == 0 || validSSHDestination(row.Host) != nil {
		return fmt.Errorf("invalid detached attachment")
	}
	return nil
}

// The SSH peer supplies eligible roots. Local history only ranks those identities.
func recentRemoteChoice(host string, targets []sessionTarget) (string, error) {
	rows, err := accountHistoryRows(attachmentBucket, validateRecentAttachment)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.Host != host {
			continue
		}
		for _, target := range targets {
			if target.Instance == row.ID {
				return cmp.Or(target.Name, target.Instance.String()), nil
			}
		}
	}
	return "", nil
}
