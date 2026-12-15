// Package sftp binds SFTP to native filesystem drivers for serving and mounting remote directories.
package sftp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

// Config contains mount settings and the endpoint opener.
type Config struct {
	History                   func(account, root string, delta VisitHistory) VisitHistory
	PeerMetadata              jsontext.Value
	Remote, Mountpoint        string
	RemoteHostname            func(string, bool) (string, error)
	ReadOnly, LiveOn          bool
	StartupTimeout, IOTimeout time.Duration
	Open                      func(context.Context) (io.ReadWriteCloser, error)
	NotificationsUnavailable  func()
	ReportStats               func(Stats)
}

// Lifecycle connects the worker's control pipe to the mount.
type Lifecycle struct {
	Ready func(MountInfo) error
	// Stop receives a callback for the graceful-unmount result.
	Stop    <-chan func(error)
	Suspend <-chan func(error)
}

type MountInfo struct {
	Root, Mountpoint string
	HomeDirectory    string
	WindowsPaths     bool
}

type nativeMount interface {
	Unmount() error
	Wait()
}

// Run cancels setup when worker ends. After readiness it first tries to
// unmount with the transport still connected so pending writes can finish.
func Run(worker context.Context, o Config, service Lifecycle) (resultErr error) {
	var stoppedReply func(error)
	defer func() {
		if stoppedReply != nil {
			stoppedReply(resultErr)
		}
	}()
	if err := worker.Err(); err != nil {
		return err
	}
	if err := CheckPlatform(); err != nil {
		return err
	}
	automaticMountpoint := o.Mountpoint == ""
	if !automaticMountpoint {
		point, err := mnt.ResolveMountpoint(o.Mountpoint, ValidateMountpoint)
		if err != nil {
			return err
		}
		o.Mountpoint = point
	}
	// The transport must outlive worker cancellation during graceful unmount.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(worker))
	defer cancel(nil)
	defer func() {
		if cause := context.Cause(ctx); cause != nil && cause != context.Canceled && !errors.Is(resultErr, cause) {
			resultErr = errors.Join(resultErr, cause)
		}
	}()
	var startupTimer *time.Timer
	var startupDeadline <-chan time.Time
	if o.StartupTimeout > 0 {
		startupTimer = time.NewTimer(o.StartupTimeout)
		startupDeadline = startupTimer.C
	}
	setup, endSetup := context.WithCancel(ctx)
	setupStopped := make(chan struct{})
	go func() {
		defer close(setupStopped)
		if startupTimer != nil {
			defer startupTimer.Stop()
		}
		select {
		case <-worker.Done():
			cancel(context.Cause(worker))
		case <-startupDeadline:
			cancel(fmt.Errorf("mount startup timed out after %s (including SSH authentication)", o.StartupTimeout))
		case <-setup.Done():
		}
	}()
	finishSetup := func() { endSetup(); <-setupStopped }
	defer finishSetup()
	session, err := openMountSession(ctx, cancel, o)
	if err != nil {
		return err
	}
	defer session.close()
	backend := session.backend
	hostname := ""
	if o.RemoteHostname != nil {
		resolved, err := o.RemoteHostname(session.root, session.windowsPaths)
		if err != nil {
			return err
		}
		if resolved != "" {
			hostname = resolved
			backend.volumeLabel = resolved
		}
	}
	if automaticMountpoint {
		root := session.root
		if session.windowsPaths && (root == "~" || strings.HasPrefix(root, "~/")) {
			root, err = mnt.ExpandRemoteHome(root, session.home)
			if err != nil {
				return fmt.Errorf("resolve Windows remote home for mount path: %w", err)
			}
			session.root = root
			session.backend.root = root
		}
		point, release, err := mnt.DefaultMountpoint(hostname, root, session.windowsPaths, ValidateMountpoint)
		if err != nil {
			return err
		}
		defer release()
		o.Mountpoint = point
	}
	var live *liveMount
	if o.LiveOn {
		live = &liveMount{worker: worker, config: o, session: session, sessionContext: ctx, root: session.root, windowsPaths: session.windowsPaths}
		defer live.close()
		backend = &backendFS{root: session.root, volumeLabel: hostname, windowsPaths: session.windowsPaths, readOnly: o.ReadOnly, live: live}
	}
	disconnect := func(reason error) {
		cancel(reason)
	}
	if automaticMountpoint && runtime.GOOS == "windows" && session.root != "/" {
		// WinFsp mounts the volume at its drive letter. Report the selected
		// subtree so shell launches resolve paths relative to the SFTP root.
		backend.mirrorPrefix = strings.Trim(mnt.MirrorPath(session.root, session.windowsPaths), "/")
		for part := range strings.SplitSeq(backend.mirrorPrefix, "/") {
			if err := mnt.ValidateName(part); err != nil {
				return fmt.Errorf("mirror remote path: %w", err)
			}
		}
	}
	mount, err := mountFTP(backend, &o.Mountpoint)
	if err != nil {
		return err
	}
	readyPoint := o.Mountpoint
	if backend.mirrorPrefix != "" {
		readyPoint = filepath.Join(o.Mountpoint+string(filepath.Separator), filepath.FromSlash(backend.mirrorPrefix))
	}
	finishSetup()
	if ctx.Err() == nil && worker.Err() == nil {
		if err := service.Ready(MountInfo{
			Root: session.root, Mountpoint: readyPoint,
			HomeDirectory: session.home, WindowsPaths: session.windowsPaths,
		}); err != nil {
			cancel(err)
		}
	}
	var done <-chan struct{}
	if ctx.Err() == nil {
		mounted := make(chan struct{})
		go func() { mount.Wait(); close(mounted) }()
		done = mounted
	}
	if live != nil && done != nil && worker.Err() == nil {
		return live.serve(mount, done, service)
	}
	const unmountGrace = 10 * time.Second
	for {
		var reply func(error)
		if ctx.Err() == nil {
			select {
			case reply = <-service.Stop:
			case <-done:
				return nil
			case <-ctx.Done():
			case <-worker.Done():
			}
		}
		stopped, stopErr := stopFTPMount(ctx, mount, disconnect, unmountGrace)
		if stopped {
			stoppedReply = reply
			return stopErr
		}
		if reply != nil {
			reply(stopErr)
		} else {
			// With no owner left to retry a busy mount, disconnect and finish.
			disconnect(stopErr)
		}
	}
}

type mountSession struct {
	backend      *backendFS
	root, home   string
	windowsPaths bool
	close        func()
}

func openMountSession(ctx context.Context, cancel context.CancelCauseFunc, o Config) (session *mountSession, err error) {
	endpoint, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	closeTransport := sync.OnceFunc(func() { _ = endpoint.Close() })
	stopTransport := context.AfterFunc(ctx, closeTransport)
	disconnect := func(reason error) {
		cancel(reason)
		closeTransport()
	}
	var account, root string
	var client *sftp.Client
	var backend *backendFS
	var stopStats func()
	var sftpWorkers sync.WaitGroup
	cleanup := sync.OnceFunc(func() {
		stopTransport()
		// Cut transport before joining any worker with outstanding SFTP I/O.
		// Client.Close itself can wait behind a blocked write.
		disconnect(nil)
		if backend != nil && backend.prefetch != nil {
			<-backend.prefetch.done
			if o.History != nil && account != "" {
				backend.prefetch.mu.Lock()
				delta := backend.prefetch.delta
				backend.prefetch.delta = nil
				backend.prefetch.mu.Unlock()
				if len(delta) > 0 {
					o.History(account, root, delta)
				}
			}
			if stopStats != nil {
				stopStats()
			}
		}
		if backend != nil {
			backend.notifications.Close()
		}
		if client != nil {
			_ = client.Close()
		}
		sftpWorkers.Wait()
	})
	defer func() {
		if session == nil {
			cleanup()
		}
	}()
	data, ready, err := OpenData(endpoint, o.ReadOnly, o.PeerMetadata, true)
	if err != nil {
		return nil, fmt.Errorf("mount agent handshake: %w", err)
	}
	account = ready.Account
	ftp := mnt.NewSFTPWire(data, o.ReportStats != nil)
	if o.IOTimeout > 0 {
		sftpWorkers.Go(func() {
			switch ftp.WaitTimeout(ctx, o.IOTimeout) {
			case 0:
			case sshfx.PacketTypeInit:
				cancel(fmt.Errorf("SFTP handshake timed out after %s", o.IOTimeout))
			default:
				cancel(fmt.Errorf("SFTP request timed out after %s; connection closed, remote writes may be incomplete or have completed; no retry performed", o.IOTimeout))
			}
		})
	}
	backend = &backendFS{readOnly: o.ReadOnly, windowsPaths: ready.WindowsPaths}
	backend.notifications = newFTPNotifications(&backend.cache, o.NotificationsUnavailable)
	client, err = openMountClient(ctx, ftp, o.IOTimeout, sftp.WithDirectoryChanges(backend.notifications.changed))
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("SFTP handshake: %w", err)
	}
	sftpWorkers.Go(func() {
		err := client.Wait()
		if err == nil {
			err = io.EOF
		}
		cancel(fmt.Errorf("SFTP disconnected: %w", err))
	})
	backend.client = client
	remote, err := mnt.ExpandRemoteHome(o.Remote, ready.HomeDirectory)
	if err != nil {
		return nil, err
	}
	root, err = backend.resolveRoot(remote)
	if err != nil {
		return nil, err
	}
	var history VisitHistory
	if o.History != nil && account != "" {
		history = o.History(account, root, nil)
	}
	backend.notifications.start(ctx, client)
	backend.notifications.enqueue(backend.root)
	if o.ReportStats != nil {
		backend.metrics = &ftpCallbackMetrics{}
		stopStats = startFTPStats(ftp, backend, o.ReportStats)
	}
	backend.prefetch = startDirectoryPrefetch(ctx, backend, history)
	return &mountSession{backend: backend, root: root, home: ready.HomeDirectory, windowsPaths: ready.WindowsPaths, close: cleanup}, nil
}

// stopFTPMount leaves a busy mount connected after a normal unmount refusal.
// It interrupts transport on timeout or transport failure before the forced wait.
func stopFTPMount(ctx context.Context, m nativeMount, disconnect func(error), grace time.Duration) (bool, error) {
	reason := context.Cause(ctx)
	wait := grace
	if reason != nil {
		disconnect(reason)
		wait = 10 * time.Second
	}
	result := make(chan error, 1)
	go func() { result <- m.Unmount() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	if reason == nil {
		select {
		case err := <-result:
			if cause := context.Cause(ctx); cause != nil {
				return true, errors.Join(cause, err)
			}
			return err == nil, err
		case <-ctx.Done():
			reason = context.Cause(ctx)
		case <-timer.C:
			reason = errors.New("unmount timed out")
		}
		timer.Stop()
		disconnect(reason)
		timer.Reset(5 * time.Second)
	}
	select {
	case e := <-result:
		if e != nil {
			return true, fmt.Errorf("%w; unmount failed: %w", reason, e)
		}
	case <-timer.C:
		return true, fmt.Errorf("%w; unmount still pending; in-flight writes may be incomplete", reason)
	}
	return true, fmt.Errorf("%w; in-flight writes may be incomplete", reason)
}
