package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sshio "github.com/jay-waves/sshore/internal/ssh"
)

const defaultMountIOTimeout = time.Minute

type ftpOptions struct {
	IOTimeoutNanos, StartupTimeoutNanos int64
	Host, Remote, Mountpoint            string
	LocalSource                         string
	SSH                                 []string
	SSHDirectory                        string
	ReadOnly, Stats, LiveOn             bool
	ExcludeMountTree                    bool `json:",omitempty"`
	ExposeMountPaths                    bool `json:",omitempty"`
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
	if o.LiveOn && o.LocalSource != "" {
		return fmt.Errorf("--live-on requires a direct mount on the client")
	}
	if len(o.SSH) != 0 {
		err := sshio.ValidateArgs(o.SSH)
		return err
	}
	return nil
}

func runMountWorker(parent context.Context, config resourceConfig, read func(any) error, enc *gob.Encoder, publish func(resourceStartup) error) (result error) {
	o := *config.Mount
	if err := validateMountConfig(o); err != nil {
		return err
	}
	s := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	unmount := make(chan func(error))
	go func() {
		defer cancel()
		for {
			var action string
			if read(&action) != nil || action != "kill" {
				return
			}
			select {
			case unmount <- func(err error) {
				var reply resourceReply
				if err != nil {
					reply.Error = err.Error()
				}
				_ = enc.Encode(reply)
			}:
			case <-ctx.Done():
				return
			}
		}
	}()
	if o.LocalSource != "" {
		return runMntExport(ctx, o, s, unmount, publish)
	}
	if o.LiveOn {
		return fmt.Errorf("native mount does not support suspension")
	}
	timeout := time.Duration(o.StartupTimeoutNanos)
	if timeout == 0 {
		timeout = defaultMountIOTimeout
	}
	expired := make(chan struct{})
	deadline := time.AfterFunc(timeout, func() {
		close(expired)
		cancel()
	})
	defer func() {
		deadline.Stop()
		select {
		case <-expired:
			result = fmt.Errorf("mount startup timed out after %s (including SSH authentication)", timeout)
		default:
		}
	}()
	dest, err := sshio.ResolveDirectDestination(ctx, sshio.Options{Host: o.Host, Args: o.SSH, Directory: o.SSHDirectory})
	if err != nil {
		return err
	}
	_, prompt := config.Auth.callbacks()
	if prompt == nil {
		prompt = promptSSHSecret
	}
	args, secret, err := nativeSSHArgs(ctx, dest, prompt)
	if err != nil {
		return err
	}
	defer clear(secret)
	if bytes.ContainsAny(secret, "\r\n") {
		return fmt.Errorf("invalid multiline SSH secret")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	worker := filepath.Join(filepath.Dir(exe), "ssho-mount")
	point := o.Mountpoint
	if runtime.GOOS == "windows" {
		worker += ".exe"
		if point == "" {
			for drive := 'Z'; drive >= 'D'; drive-- {
				if _, err := os.Stat(string(drive) + ":\\"); os.IsNotExist(err) {
					point = string(drive) + ":"
					break
				}
			}
			if point == "" {
				return fmt.Errorf("no free drive letter")
			}
		}
		args = append(args, "--mirror")
	} else {
		if worker == "/usr/bin/ssho-mount" {
			worker = "/usr/lib/ssho/ssho-mount"
		}
		if point == "" {
			point, err = os.MkdirTemp("", "ssho-mount-")
			if err != nil {
				return err
			}
			defer os.Remove(point)
		}
	}
	args = append(args, "--managed", "--remote-root", o.Remote, "--mount-point", point)
	if o.ReadOnly {
		args = append(args, "--read-only")
	}
	if o.Stats {
		args = append(args, "--stats")
	}
	cmd := exec.CommandContext(ctx, worker, args...)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	if _, err := input.Write(secret); err != nil {
		return err
	}
	clear(secret)
	if _, err := input.Write([]byte{'\n'}); err != nil {
		return err
	}
	scanner := bufio.NewScanner(output)
	scanner.Buffer(nil, 8192)
	if !scanner.Scan() {
		return fmt.Errorf("native mount failed before preparation")
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) != 4 || fields[0] != "prepare" || net.ParseIP(fields[2]) == nil ||
		(fields[3] != "windows" && fields[3] != "unix") {
		return fmt.Errorf("invalid native mount preparation")
	}
	hostname, address, windows := fields[1], fields[2], fields[3] == "windows"
	if !scanner.Scan() || !validMountRoot(scanner.Text()) {
		return fmt.Errorf("invalid remote home")
	}
	s.record.RemoteHome = path.Clean(scanner.Text())
	if !scanner.Scan() || !validMountRoot(scanner.Text()) {
		return fmt.Errorf("invalid remote root")
	}
	root := path.Clean(scanner.Text())
	if err := prepareHostMount(ctx, s.record.UID, hostname, address, root, windows); err != nil {
		return err
	}
	if _, err := io.WriteString(input, "mount\n"); err != nil {
		return err
	}
	if !scanner.Scan() || scanner.Text() != "ready" {
		return fmt.Errorf("native mount did not become ready")
	}
	if !deadline.Stop() {
		<-expired
		return context.DeadlineExceeded
	}
	dest.PeerIP = address
	s.record.PeerHostname, s.record.HostIP = hostname, address
	s.record.Remote, s.record.WindowsPaths = root, windows
	s.record.Mountpoint = mountPath(point)
	if runtime.GOOS == "windows" {
		// The volume exposes synthetic ancestors. Only the subtree is a shell destination.
		relative := strings.TrimPrefix(mnt.MirrorPath(root, windows), "/")
		s.record.Mountpoint = filepath.Join(s.record.Mountpoint, filepath.FromSlash(relative))
	}
	ready := mountStartup{Destination: dest, WindowsPaths: windows}
	if err := publish(resourceStartup{ResourceRecord: s.record, Mount: &ready}); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case err := <-done:
			return err
		case reply := <-unmount:
			if runtime.GOOS == "windows" {
				input.Close()
			} else if out, err := exec.CommandContext(ctx, "fusermount3", "-u", "--", point).CombinedOutput(); err != nil {
				reply(fmt.Errorf("unmount %s: %w: %s", point, err, bytes.TrimSpace(out)))
				continue
			}
			err := <-done
			reply(err)
			return err
		}
	}
}
