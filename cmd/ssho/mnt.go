package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
)

const defaultMountIOTimeout = time.Minute

type mountOptions struct {
	IOTimeoutNanos, StartupTimeoutNanos int64
	Host, Remote                        string
	LocalSource                         string
	SSH                                 []string
	SSHDirectory                        string
	ReadOnly, Stats, NoReconnect        bool
	ExcludeMountTree                    bool `json:",omitempty"`
	ExposeMountPaths                    bool `json:",omitempty"`
}

func validateMountConfig(o mountOptions) error {
	if err := validSSHDestination(o.Host); err != nil {
		return err
	}
	if o.Remote == "" || strings.ContainsRune(o.Remote, 0) || strings.ContainsRune(o.LocalSource, 0) {
		return fmt.Errorf("invalid mount endpoints")
	}
	if o.IOTimeoutNanos < 0 || o.StartupTimeoutNanos < 0 {
		return fmt.Errorf("invalid mount timeout")
	}

	if len(o.SSH) != 0 {
		err := sshio.ValidateArgs(o.SSH)
		return err
	}
	return nil
}

type mountHandoff func(ResourceRecord, *registeredMount, resourceStop) error

func (tasks *daemonTasks) runNativeMount(parent context.Context, request localDaemonRequest, log io.Writer, handoff mountHandoff,
	prompt func(context.Context, string) ([]byte, error)) (result error) {
	config := request.Resource
	o := *config.Mount
	if err := validateMountConfig(o); err != nil {
		return err
	}
	record := config.record()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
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
	args, secret, err := nativeSSHArgs(ctx, dest, prompt)
	if err != nil {
		return err
	}
	defer clear(secret)
	if bytes.ContainsAny(secret, "\r\n") {
		return fmt.Errorf("invalid multiline SSH secret")
	}
	reverse := o.LocalSource != ""
	name := "ssho-mount"
	if reverse {
		name = "ssho-export"
		args = append(args, "--root", o.LocalSource)
		if o.ExcludeMountTree {
			args = append(args, "--exclude-mount-tree")
		}
	} else {
		args = append(args, "--remote-root", o.Remote)
		if o.ReadOnly {
			if dir, err := os.UserCacheDir(); err == nil {
				key := fmt.Sprintf("%q/%q/%q/%q/%q/%q", config.AccountID, o.Host, dest.User, dest.Host, dest.Port, o.Remote)
				name := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
				args = append(args, "--visit-history", filepath.Join(dir, "sshore", "visits", name))
			}
		}
	}
	worker, err := nativeWorkerPath(name)
	if err != nil {
		return err
	}
	args = append(args, "--managed")
	if o.ReadOnly {
		args = append(args, "--read-only")
	}
	if o.NoReconnect {
		args = append(args, "--no-reconnect")
	}
	if o.Stats {
		args = append(args, "--stats")
	}
	cmd := exec.CommandContext(ctx, worker, args...)
	sys.DetachWorker(cmd)
	cmd.Dir, cmd.Env, cmd.Stderr = request.Directory, request.Env, log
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
	if reverse {
		peer := PeerTask{AccountID: config.AccountID, UID: config.UID, ProtocolVersion: protocolVersion,
			Kind: "mount", Detail: localHostname(), ReadOnly: o.ReadOnly}
		if err := writeControlJSONLimit(input, dialRequest{Operation: "mount", ProtocolVersion: protocolVersion, Mount: &peer}, maxRemoteTaskSize); err != nil {
			return err
		}
	}
	scanner := bufio.NewScanner(output)
	scanner.Buffer(nil, 8192)
	if !scanner.Scan() {
		return fmt.Errorf("native mount failed before preparation")
	}
	if reverse {
		point, ok := strings.CutPrefix(scanner.Text(), "ready ")
		if !ok || point == "" || strings.ContainsAny(point, "\x00\r\n") {
			return fmt.Errorf("invalid reverse mount point")
		}
		if !deadline.Stop() {
			<-expired
			return context.DeadlineExceeded
		}
		record.Remote, record.Mountpoint = o.LocalSource, point
		if err := handoff(record, nil, input.Close); err != nil {
			return err
		}
		return cmd.Wait()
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
	record.RemoteHome = path.Clean(scanner.Text())
	if !scanner.Scan() || !validMountRoot(scanner.Text()) {
		return fmt.Errorf("invalid remote root")
	}
	root := path.Clean(scanner.Text())
	if err := tasks.prepareHostMount(record.UID, hostname, address, root, windows); err != nil {
		return err
	}
	if _, err := io.WriteString(input, "mount\n"); err != nil {
		return err
	}
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "ready ") {
		return fmt.Errorf("native mount did not become ready")
	}
	if !deadline.Stop() {
		<-expired
		return context.DeadlineExceeded
	}
	dest.PeerIP = address
	record.PeerHostname, record.HostIP = hostname, address
	record.Remote, record.WindowsPaths = root, windows
	record.Mountpoint = mountPath(strings.TrimPrefix(scanner.Text(), "ready "))
	if !filepath.IsAbs(record.Mountpoint) {
		return fmt.Errorf("invalid native mount point")
	}
	mount := newRegisteredMount(ctx, o, request.Directory, mountStartup{Destination: dest, WindowsPaths: windows})
	// Closing the command pipe also stops a worker in reconnect backoff.
	if err := handoff(record, mount, input.Close); err != nil {
		return err
	}
	return cmd.Wait()
}
