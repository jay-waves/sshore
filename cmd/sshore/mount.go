package main

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/files/mountfs"
	"github.com/jay-waves/sshore/internal/release"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	bolt "go.etcd.io/bbolt"
)

const defaultMountIOTimeout = time.Minute

// Direct and locally approved mounts use the same worker configuration.
type ftpOptions struct {
	ApprovalID                          string
	ResumePID                           int
	Connection                          *recentConnection
	IOTimeoutNanos, StartupTimeoutNanos int64
	Host, Remote, Mountpoint            string
	LocalSource                         string
	SSH                                 []string
	ReadOnly, Stats, LiveOn             bool
	ImportHome                          bool `json:",omitempty"`
	Name                                string
}

func validateMountConfig(o ftpOptions) error {
	if err := validSSHDestination(o.Host); err != nil {
		return err
	}
	if o.Remote == "" || strings.ContainsRune(o.Remote, 0) || strings.ContainsRune(o.Mountpoint, 0) {
		return fmt.Errorf("invalid mount endpoints")
	}
	if o.IOTimeoutNanos < 0 || o.StartupTimeoutNanos < 0 {
		return fmt.Errorf("invalid mount timeout")
	}
	if o.LiveOn && (o.LocalSource != "" || o.Connection != nil) {
		return fmt.Errorf("--live-on requires a direct mount on the client")
	}
	if o.Connection != nil || o.ApprovalID != "" || o.ResumePID != 0 {
		if o.Connection == nil || o.Connection.Instance == 0 || o.ResumePID <= 0 || !validRequestID(o.ApprovalID) || o.Connection.Host != o.Host {
			return fmt.Errorf("invalid mount approval")
		}
		return validateRecentConnection(*o.Connection)
	}
	if len(o.SSH) != 0 {
		_, _, err := parseSSHOptions(o.SSH)
		return err
	}
	return nil
}

func readMountApprovalPath(input reviewPromptReader, hint string) (string, error) {
	return readReviewPath(input, "Mountpoint (Enter to approve, blank for auto-assign, Ctrl-C to cancel): ", hint, true, mountfs.ResolveMountpoint)
}

var mountHistoryBucket = []byte("mount-visits")

// Mount workers read history once and merge their in-memory visits on unmount.
func mountVisitHistory(account, root string, delta mountfs.VisitHistory) mountfs.VisitHistory {
	if !validMachineID(account) {
		return nil
	}
	state, err := statePath("")
	if err != nil {
		return nil
	}
	key := sha256.Sum256([]byte(account + "\x00" + root))
	const maxHistoryBytes = mountfs.VisitHistoryLimit * (6*4096 + 128)
	var history mountfs.VisitHistory
	err = historyTransaction(state, len(delta) > 0, func(tx *bolt.Tx) error {
		bucket := tx.Bucket(mountHistoryBucket)
		if bucket != nil {
			data := bucket.Get(key[:])
			if len(data) > 0 && len(data) <= maxHistoryBytes {
				if err := json.Unmarshal(data, &history); err != nil || len(history) > mountfs.VisitHistoryLimit {
					history = nil
				}
			}
		}
		if history == nil {
			history = mountfs.VisitHistory{}
		}
		history.Merge(delta, time.Now())
		if len(delta) == 0 {
			return nil
		}
		if len(history) == 0 {
			if bucket != nil {
				return bucket.Delete(key[:])
			}
			return nil
		}
		data, err := marshalBoundedStateJSON("mount visit history", history, maxHistoryBytes)
		if err != nil {
			return err
		}
		bucket, err = tx.CreateBucketIfNotExists(mountHistoryBucket)
		if err != nil {
			return err
		}
		return bucket.Put(key[:], data)
	})
	if err != nil {
		return nil
	}
	return history
}

func executeMount(o ftpOptions) (int, error) {
	if o.LocalSource != "" {
		source, err := sys.ExpandHome(o.LocalSource)
		if err != nil {
			return 1, err
		}
		source, err = sys.Abs(source)
		if err != nil {
			return 1, err
		}
		info, err := os.Stat(source)
		if err != nil {
			return 1, err
		}
		if !info.IsDir() {
			return 1, fmt.Errorf("mount source must be a directory")
		}
		o.LocalSource = source
	} else if err := mountfs.CheckPlatform(); err != nil {
		return 1, err
	}
	if err := startResources(context.Background(), []resourceConfig{{Mount: &o}}, reportResourceStartup); err != nil {
		return 1, err
	}
	return 0, nil
}

func runFTPMount(ctx context.Context, o ftpOptions, s *resourceService, lifecycle mountfs.Lifecycle, destination *sshio.Destination) error {
	if !release.Valid(version) {
		return fmt.Errorf("mount requires a full ssho release, got %q", version)
	}
	c := mountfs.Config{
		Remote: o.Remote, Mountpoint: o.Mountpoint, Version: version, Name: o.Name,
		ReadOnly: o.ReadOnly, LiveOn: o.LiveOn, StartupTimeout: time.Duration(o.StartupTimeoutNanos), IOTimeout: time.Duration(o.IOTimeoutNanos),
		History: mountVisitHistory,
		NotificationsUnavailable: func() {
			fmt.Fprintln(os.Stderr, "File notifications unavailable; using short-lived metadata caches.")
		},
	}
	if o.Stats {
		c.ReportStats = func(stats mountfs.Stats) {
			_ = json.MarshalEncode(jsontext.NewEncoder(os.Stderr), struct {
				Type string
				mountfs.Stats
			}{Type: "mount_stats", Stats: stats})
		}
	}
	c.PeerMetadata, _ = json.Marshal(s.peerTask("export " + s.record.Remote))
	if o.Connection != nil {
		c.Approval = &mountfs.Approval{Session: o.Connection.Session, PID: o.ResumePID, ID: o.ApprovalID, Instance: o.Connection.Instance.String(), Path: o.Remote, ReadOnly: o.ReadOnly}
		c.Open = func(ctx context.Context) (io.ReadWriteCloser, error) {
			request := approvedResourceRequest(o.Connection.Session, o.ResumePID, o.ApprovalID, operation{Kind: "mount", Path: o.Remote, ReadOnly: o.ReadOnly})
			return openIndependentResource(ctx, *o.Connection, request, s.auth, destination, s.observePeer)
		}
	} else {
		connection := sshConnectionOptions(options{host: o.Host, ssh: o.SSH})
		auth := s.auth
		connection.Environment = os.Environ()
		connection.Directory = s.directory
		connection.Confirm, connection.Secret = auth.callbacks()
		connection = withSSHDiagnostics(connection, os.Stderr, auth)
		c.Open = func(ctx context.Context) (io.ReadWriteCloser, error) {
			req := remoteServiceRequest{Operation: "mount-agent", onHost: s.observePeer}
			route := connection
			first := destination.Host == ""
			if !first {
				req.onHost = nil
				route.Confirm, route.Secret = nil, nil
				route.ExpectedDestination = destination
			}
			process, err := sshio.Start(ctx, remoteService(route, req), os.Stderr)
			if err != nil {
				return nil, err
			}
			if first {
				*destination = process.Destination()
			}
			return mountSSHStream{Process: process}, nil
		}
	}
	return mountfs.Run(ctx, c, lifecycle)
}

type mountSSHStream struct{ *sshio.Process }

func (s mountSSHStream) Close() error { return s.CloseAndWait() }

func runMountWorker(parent context.Context, config resourceConfig, read func(any) error, enc *jsontext.Encoder, publish func(resourceStartup) error) error {
	o := *config.Mount
	if err := validSession(o.Name); err != nil {
		return err
	}
	if err := validateMountConfig(o); err != nil {
		return err
	}
	s := &resourceService{record: config.record(), auth: config.Auth}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	unmount, suspend := make(chan func(error)), make(chan func(error))
	go func() {
		defer cancel()
		for {
			var action string
			if err := read(&action); err != nil {
				return
			}
			var requests chan func(error)
			switch {
			case action == "kill":
				requests = unmount
			case action == "suspend" && o.LiveOn:
				requests = suspend
			default:
				return
			}
			select {
			case requests <- func(err error) {
				var reply resourceReply
				if err != nil {
					reply.Error = err.Error()
				}
				_ = json.MarshalEncode(enc, reply)
			}:
			case <-ctx.Done():
				return
			}
		}
	}()
	var destination sshio.Destination
	ready := func(info mountfs.MountInfo) error {
		s.record.Remote, s.record.Mountpoint = info.Root, info.Mountpoint
		return publish(resourceStartup{resourceRecord: s.record, Mount: &mountStartup{
			Alias: info.Alias, WindowsPaths: info.WindowsPaths, Destination: destination,
		}})
	}
	lifecycle := mountfs.Lifecycle{Ready: ready, Stop: unmount, Suspend: suspend}
	if o.LocalSource != "" {
		return runMountExport(ctx, o, s, unmount, publish)
	}
	return runFTPMount(ctx, o, s, lifecycle, &destination)
}
