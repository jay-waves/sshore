package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/mnt/sftp"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
)

type mountExportRequest struct {
	Peer                                peerRecord
	Name, Mountpoint                    string
	ReadOnly, Stats, ExcludeMountTree   bool
	IOTimeoutNanos, StartupTimeoutNanos int64
}

func runMountExport(parent context.Context, o ftpOptions, service *resourceService, stop <-chan func(error), publish func(resourceStartup) error) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var deadline *time.Timer
	if timeout := time.Duration(o.StartupTimeoutNanos); timeout > 0 {
		deadline = time.AfterFunc(timeout, func() {
			cancel(fmt.Errorf("mount startup timed out after %s (including SSH authentication)", timeout))
		})
		defer deadline.Stop()
	}
	root, err := os.OpenRoot(o.LocalSource)
	if err != nil {
		return err
	}
	defer root.Close()
	name := o.Name
	mount := &mountExportRequest{
		Name: name, Mountpoint: o.Mountpoint, ReadOnly: o.ReadOnly, Stats: o.Stats, ExcludeMountTree: o.ExcludeMountTree,
		Peer:           service.peerTask("mount " + name),
		IOTimeoutNanos: o.IOTimeoutNanos, StartupTimeoutNanos: o.StartupTimeoutNanos,
	}
	connection := sshConnectionOptions(options{host: o.Host, ssh: o.SSH})
	connection.Environment = os.Environ()
	connection.Confirm, connection.Secret = service.auth.callbacks()
	req := remoteServiceRequest{Operation: "mount-export", Mount: mount, onHost: service.observePeer}
	process, err := sshio.Start(ctx, withSSHDiagnostics(remoteService(connection, req), os.Stderr, service.auth), os.Stderr)
	if err != nil {
		return err
	}
	defer process.CloseAndWait()
	mux, err := sshio.NewStreamMux(process, true)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.OpenStream()
	if err != nil {
		return err
	}
	defer control.Close()
	data, err := mux.OpenStream()
	if err != nil {
		return err
	}
	defer data.Close()
	account, _ := localMachineIdentity()
	exported := make(chan struct{})
	go func() {
		defer close(exported)
		_ = sftp.ServeExport(data, version, backwardCompatible == "true", account, root, o.ReadOnly, o.ExcludeMountTree)
	}()
	defer func() {
		_ = data.Close()
		<-exported
	}()
	var startup resourceStartup
	if err := readControlJSON(control, &startup); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("remote mount startup: %w", err)
	}
	if startup.Error != "" {
		return fmt.Errorf("remote mount startup: %s", startup.Error)
	}
	if deadline != nil && !deadline.Stop() {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	service.record.Remote, service.record.Mountpoint = o.LocalSource, startup.Mountpoint
	if err := publish(resourceStartup{resourceRecord: service.record}); err != nil {
		return err
	}
	remoteDone := make(chan struct{})
	go func() {
		_ = process.Wait()
		close(remoteDone)
	}()
	for {
		select {
		case reply := <-stop:
			err := writeControlJSON(control, "kill")
			if err == nil {
				var result resourceReply
				err = readControlJSON(control, &result)
				if err == nil && result.Error != "" {
					err = fmt.Errorf("%s", result.Error)
				}
			}
			reply(err)
			if err == nil {
				return nil
			}
		case <-remoteDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func serveMountExport(request *mountExportRequest) error {
	if request == nil || validOptionalAlias(request.Name) != nil || request.IOTimeoutNanos < 0 || request.StartupTimeoutNanos < 0 {
		return fmt.Errorf("invalid mount export request")
	}
	if err := validateRemoteTask(request.Peer); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()
	mux, err := sshio.NewStreamMux(agentStdio(), false)
	if err != nil {
		return err
	}
	defer mux.Close()
	control, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	defer control.Close()
	data, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	defer data.Close()
	unmount := make(chan func(error))
	go func() {
		defer cancel()
		for {
			var action string
			if readControlJSON(control, &action) != nil || action != "kill" {
				return
			}
			select {
			case unmount <- func(err error) {
				var reply resourceReply
				if err != nil {
					reply.Error = err.Error()
				}
				_ = writeControlJSON(control, reply)
			}:
			case <-ctx.Done():
				return
			}
		}
	}()
	mountpoint, err := sys.ExpandHome(request.Mountpoint)
	if err != nil {
		_ = writeControlJSON(control, resourceStartup{Error: err.Error()})
		return err
	}
	if err := os.MkdirAll(filepath.Dir(mountpoint), 0700); err != nil {
		_ = writeControlJSON(control, resourceStartup{Error: err.Error()})
		return err
	}
	created := false
	if runtime.GOOS != "windows" {
		if err := os.Mkdir(mountpoint, 0700); err != nil {
			_ = writeControlJSON(control, resourceStartup{Error: fmt.Sprintf("remote mountpoint %s is unavailable: %v", mountpoint, err)})
			return err
		}
		created = true
	}
	if created {
		defer os.Remove(mountpoint)
	}
	config := sftp.Config{
		Remote: "/", Mountpoint: mountpoint, Name: request.Name, Version: version, ReadOnly: request.ReadOnly,
		StartupTimeout: time.Duration(request.StartupTimeoutNanos), IOTimeout: time.Duration(request.IOTimeoutNanos),
		Open: func(context.Context) (io.ReadWriteCloser, error) { return data, nil },
	}
	if request.Stats {
		config.ReportStats = func(stats sftp.Stats) {
			_ = json.MarshalEncode(jsontext.NewEncoder(os.Stderr), struct {
				Type string
				sftp.Stats
			}{Type: "mount_stats", Stats: stats})
		}
	}
	ready := false
	var releasePeer func()
	defer func() {
		if releasePeer != nil {
			releasePeer()
		}
	}()
	err = sftp.Run(ctx, config, sftp.Lifecycle{
		Ready: func(info sftp.MountInfo) error {
			releasePeer = beginIncomingTask(request.Peer, func() {
				select {
				case unmount <- func(error) {}:
				case <-ctx.Done():
				}
			})
			ready = true
			return writeControlJSON(control, resourceStartup{resourceRecord: resourceRecord{Mountpoint: info.Mountpoint}})
		},
		Stop: unmount,
	})
	if err != nil && !ready {
		_ = writeControlJSON(control, resourceStartup{Error: err.Error()})
	}
	return err
}
