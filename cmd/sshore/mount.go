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

	"github.com/jay-waves/sshore/internal/ipc"
	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/mnt/sftp"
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
	SSHDirectory                        string
	ReadOnly, Stats, LiveOn             bool
	ExcludeMountTree                    bool `json:",omitempty"`
	ExposeMountPaths                    bool `json:",omitempty"`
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
	return readReviewPath(input, "Mountpoint (Enter to approve, blank for auto-assign, Ctrl-C to cancel): ", hint, true,
		func(path string) (string, error) { return mnt.ResolveMountpoint(path, sftp.ValidateMountpoint) })
}

var mountHistoryBucket = []byte("mount-visits")

// Mount workers read history once and merge their in-memory visits on unmount.
func mountVisitHistory(account, root string, delta sftp.VisitHistory) sftp.VisitHistory {
	if !validMachineID(account) {
		return nil
	}
	state, err := statePath("")
	if err != nil {
		return nil
	}
	key := sha256.Sum256([]byte(account + "\x00" + root))
	const maxHistoryBytes = sftp.VisitHistoryLimit * (6*4096 + 128)
	var history sftp.VisitHistory
	err = historyTransaction(state, len(delta) > 0, func(tx *bolt.Tx) error {
		bucket := tx.Bucket(mountHistoryBucket)
		if bucket != nil {
			data := bucket.Get(key[:])
			if len(data) > 0 && len(data) <= maxHistoryBytes {
				if err := json.Unmarshal(data, &history); err != nil || len(history) > sftp.VisitHistoryLimit {
					history = nil
				}
			}
		}
		if history == nil {
			history = sftp.VisitHistory{}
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
	} else if err := sftp.CheckPlatform(); err != nil {
		return 1, err
	}
	record, err := launchMount(context.Background(), o)
	if err != nil {
		return 1, err
	}
	reportResourceStartup(record)
	return 0, nil
}

func runFTPMount(ctx context.Context, o ftpOptions, s *resourceService, lifecycle sftp.Lifecycle, destination *sshio.Destination) error {
	if !ipc.ValidVersion(version) {
		return fmt.Errorf("mount requires a full ssho release, got %q", version)
	}
	var hostname string
	observeHost := func(info hostInfo) {
		hostname = info.Hostname
		s.observePeer(info)
	}
	c := sftp.Config{
		Remote: o.Remote, Mountpoint: o.Mountpoint, Version: version, Name: o.Name,
		MountpointName: func(root string, windows bool) (string, error) {
			if hostname == "" {
				return "", fmt.Errorf("remote host did not report its hostname")
			}
			address := destination.ObservedAddress("")
			s.record.HostIP = address
			if err := prepareHostMount(ctx, s.record.UID, hostname, address, root, windows); err != nil {
				return "", err
			}
			return hostname, nil
		},
		BackwardCompatible: backwardCompatible == "true",
		ReadOnly:           o.ReadOnly, LiveOn: o.LiveOn, StartupTimeout: time.Duration(o.StartupTimeoutNanos), IOTimeout: time.Duration(o.IOTimeoutNanos),
		History: mountVisitHistory,
		NotificationsUnavailable: func() {
			fmt.Fprintln(os.Stderr, "File notifications unavailable; using short-lived metadata caches.")
		},
	}
	if o.Stats {
		c.ReportStats = func(stats sftp.Stats) {
			_ = json.MarshalEncode(jsontext.NewEncoder(os.Stderr), struct {
				Type string
				sftp.Stats
			}{Type: "mount_stats", Stats: stats})
		}
	}
	c.PeerMetadata, _ = json.Marshal(s.peerTask("export " + s.record.Remote))
	if o.Connection != nil {
		c.Approval = &sftp.Approval{Session: o.Connection.Session, PID: o.ResumePID, ID: o.ApprovalID, Instance: o.Connection.Instance.String(), Path: o.Remote, ReadOnly: o.ReadOnly}
		c.Open = func(ctx context.Context) (io.ReadWriteCloser, error) {
			request := approvedResourceRequest(o.Connection.Session, o.ResumePID, o.ApprovalID, operation{Kind: "mount", Path: o.Remote, ReadOnly: o.ReadOnly})
			return openIndependentResource(ctx, *o.Connection, request, s.auth, destination, observeHost)
		}
	} else {
		connection := sshConnectionOptions(options{host: o.Host, ssh: o.SSH})
		auth := s.auth
		connection.Environment = os.Environ()
		connection.Directory = s.directory
		connection.Confirm, connection.Secret = auth.callbacks()
		connection = withSSHDiagnostics(connection, os.Stderr, auth)
		c.Open = func(ctx context.Context) (io.ReadWriteCloser, error) {
			req := remoteServiceRequest{Operation: "mount-agent", onHost: observeHost}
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
	return sftp.Run(ctx, c, lifecycle)
}

type mountSSHStream struct{ *sshio.Process }

func (s mountSSHStream) Close() error { return s.CloseAndWait() }

func runMountWorker(parent context.Context, config resourceConfig, read func(any) error, enc *jsontext.Encoder, publish func(resourceStartup) error) error {
	o := *config.Mount
	if err := validOptionalAlias(o.Name); err != nil {
		return err
	}
	if err := validateMountConfig(o); err != nil {
		return err
	}
	s := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth}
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
	ready := func(info sftp.MountInfo) error {
		s.record.Remote, s.record.Mountpoint = info.Root, mountPath(info.Mountpoint)
		s.record.RemoteHome = info.HomeDirectory
		s.record.WindowsPaths = info.WindowsPaths
		return publish(resourceStartup{resourceRecord: s.record, Mount: &mountStartup{
			WindowsPaths: info.WindowsPaths, Destination: destination,
		}})
	}
	lifecycle := sftp.Lifecycle{Ready: ready, Stop: unmount, Suspend: suspend}
	if o.LocalSource != "" {
		return runMountExport(ctx, o, s, unmount, publish)
	}
	return runFTPMount(ctx, o, s, lifecycle, &destination)
}
