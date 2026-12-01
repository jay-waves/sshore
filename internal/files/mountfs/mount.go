// Package mountfs serves and mounts remote directories using SFTP and native filesystem drivers.
package mountfs

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/ssh"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

// Config contains mount settings and endpoint openers. Open provides the
// data channel for direct SSH or the transport for an approved mount.
type Config struct {
	History                     func(account, root string, delta VisitHistory) VisitHistory
	PeerMetadata                jsontext.Value
	Approval                    *Approval
	Remote, Mountpoint, Version string
	Name                        string
	ReadOnly, DirectIO          bool
	StartupTimeout, IOTimeout   time.Duration
	Open                        func(context.Context) (io.ReadWriteCloser, error)
	SelectPaths                 func(context.Context, files.DirectoryReader, string) (string, string, error)
	NotificationsUnavailable    func()
	ReportStats                 func(Stats)
}

// Lifecycle connects the worker's control pipe to the mount.
type Lifecycle struct {
	Ready func(string, string) error
	// Stop receives a callback for the graceful-unmount result.
	Stop <-chan func(error)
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
	cleanup := func() {}
	var automaticMountpoint bool
	defer func() { cleanup() }()
	prepareMountpoint := func() error {
		automaticMountpoint = o.Mountpoint == ""
		if automaticMountpoint {
			point, release, err := defaultMountpoint(o.Name)
			if err == nil {
				o.Mountpoint, cleanup = point, release
			}
			return err
		}
		var err error
		o.Mountpoint, err = ResolveMountpoint(o.Mountpoint)
		return err
	}
	if o.SelectPaths == nil {
		if err := prepareMountpoint(); err != nil {
			return err
		}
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
	endpoint, err := o.Open(ctx)
	if err != nil {
		return err
	}
	session, err := ssh.NewStreamMux(endpoint, true)
	if err != nil {
		_ = endpoint.Close()
		return err
	}
	closeTransport := sync.OnceFunc(func() { _ = session.Close() })
	stopTransport := context.AfterFunc(ctx, closeTransport)
	defer stopTransport()
	disconnect := func(reason error) {
		cancel(reason)
		closeTransport()
	}
	var account, root string
	var client *sftp.Client
	var backend *backendFS
	var stopStats func()
	var sftpWorkers sync.WaitGroup
	defer func() {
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
			backend.notifications.Close()
		}
		if client != nil {
			_ = client.Close()
		}
		sftpWorkers.Wait()
	}()
	data, ready, err := OpenData(session, o.Version, o.Approval, o.PeerMetadata)
	if err != nil {
		return fmt.Errorf("mount agent handshake: %w", err)
	}
	account = ready.Account
	var events *mountStream
	if watch, err := session.OpenStream(); err == nil {
		events = newMountStream(watch)
	}
	ftp := files.NewSFTPWire(data, o.ReportStats != nil)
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
	// The same limit covers directory replies on every client and 128 KiB FUSE reads in two requests.
	client, err = openMountClient(ctx, ftp, o.IOTimeout)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("SFTP handshake: %w", err)
	}
	sftpWorkers.Go(func() {
		err := client.Wait()
		if err == nil {
			err = io.EOF
		}
		cancel(fmt.Errorf("SFTP disconnected: %w", err))
	})
	backend = &backendFS{client: client, readOnly: o.ReadOnly, directIO: o.DirectIO}
	if o.SelectPaths != nil {
		o.Remote, o.Mountpoint, err = o.SelectPaths(ctx, backend.browseDirectory, ready.HomeDirectory)
		if err != nil {
			return err
		}
		if err := prepareMountpoint(); err != nil {
			return err
		}
	}
	remote, err := files.ExpandRemoteHome(o.Remote, ready.HomeDirectory)
	if err != nil {
		return err
	}
	root, err = backend.resolveRoot(remote)
	if err != nil {
		return err
	}
	var history VisitHistory
	if o.History != nil && account != "" {
		history = o.History(account, root, nil)
	}
	backend.notifications = startFTPNotifications(events, &backend.cache, o.NotificationsUnavailable)
	backend.notifications.enqueue(backend.root)
	if o.ReportStats != nil {
		backend.metrics = &ftpCallbackMetrics{}
		stopStats = startFTPStats(ftp, backend, o.ReportStats)
	}
	backend.prefetch = startDirectoryPrefetch(ctx, backend, history)
	mount, point, err := mountFTP(backend, o.Mountpoint, automaticMountpoint)
	if err != nil {
		return err
	}
	o.Mountpoint = point
	finishSetup()
	if ctx.Err() == nil && worker.Err() == nil {
		if err := service.Ready(root, o.Mountpoint); err != nil {
			cancel(err)
		}
	}
	var done <-chan struct{}
	if ctx.Err() == nil {
		mounted := make(chan struct{})
		go func() { mount.Wait(); close(mounted) }()
		done = mounted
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
