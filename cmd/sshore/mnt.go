package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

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

func runMountWorker(parent context.Context, config resourceConfig, read func(any) error, enc *gob.Encoder, publish func(resourceStartup) error) error {
	o := *config.Mount
	if err := validateMountConfig(o); err != nil {
		return err
	}
	s := &resourceService{record: config.record(), accountID: config.AccountID, auth: config.Auth}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	unmount := make(chan func(error))
	go func() {
		var action string
		if read(&action) != nil || action != "kill" {
			cancel()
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
		}
	}()
	if o.LocalSource != "" {
		return runMntExport(ctx, o, s, unmount, publish)
	}
	if o.LiveOn {
		return fmt.Errorf("native mount does not support suspension")
	}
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
	args = append(args, "--remote-root", o.Remote, "--mount-point", point)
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
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		return fmt.Errorf("native mount did not become ready")
	}
	s.record.Remote, s.record.Mountpoint = o.Remote, mountPath(point)
	if err := publish(resourceStartup{ResourceRecord: s.record, Mount: &mountStartup{Destination: dest}}); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case reply := <-unmount:
		if runtime.GOOS == "windows" {
			input.Close()
		} else if err := exec.CommandContext(ctx, "fusermount3", "-u", "--", point).Run(); err != nil {
			reply(err)
			return err
		}
		err := <-done
		reply(err)
		return err
	}
}
