package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/workerargs"
	"github.com/jay-waves/sshore/internal/wsl"
)

type mountWorkerArgs struct {
	Root             string `arg:"--root"`
	ExcludeMountTree bool   `arg:"--exclude-mount-tree"`
	RemoteRoot       string `arg:"--remote-root"`
	Managed          bool   `arg:"--managed"`
	ReadOnly         bool   `arg:"--read-only"`
	NoReconnect      bool   `arg:"--no-reconnect"`
}

func runMount(parsed cliArguments) (int, error) {
	// Consume the managed PowerShell request before starting any workers.
	enter := os.Getenv("SSHO_PWSH_MOUNT") == "1"
	if enter {
		os.Unsetenv("SSHO_PWSH_MOUNT")
	}
	printImport := func(path string) {
		if enter {
			fmt.Fprint(os.Stdout, "ssho:cd:")
		}
		fmt.Fprintln(os.Stdout, path)
	}
	endpoint := parsed.operand(0)
	debugf("mount request: endpoint=%s", endpoint)
	host, remote := "", ""
	var err error
	if !strings.ContainsAny(endpoint, ":/\\") {
		host = endpoint
	} else {
		host, remote, err = splitMountEndpoint(endpoint)
	}
	if err != nil {
		return 2, err
	}
	target := parsed.operand(1)
	if host == "local" {
		if parsed.has("--no-reconnect") {
			return 2, usage("--no-reconnect requires a direct SSH mount")
		}
		if target == "" || target == "local" {
			return 2, usage("a local mount source requires an explicit remote host")
		}
		if err := validateHostOperand("mount", target); err != nil {
			return 2, err
		}
		if parsed.has("--read-only") {
			return 2, usage("mount local HOST does not accept --read-only")
		}
		if endpoint != "local" && !filepath.IsAbs(remote) {
			return 2, usage("local: requires an absolute directory path")
		}
		source, isHome, err := localMountSource(remote)
		if err != nil {
			return 1, err
		}
		wd, err := os.Getwd()
		if err != nil {
			return 1, err
		}
		o := mountOptions{Host: target, SSH: parsed.ssh, SSHDirectory: wd, Remote: "/",
			LocalSource: source, ExcludeMountTree: isHome,
			IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds()}
		if err := validateMountConfig(o); err != nil {
			return 2, err
		}
		record, err := launchMount(context.Background(), o)
		if err != nil {
			return 1, fmt.Errorf("reverse mount %s: %w", target, err)
		}
		reportResourceStartup(record)
		fmt.Fprintln(os.Stdout, record.Mountpoint)
		return 0, nil
	}
	if len(parsed.operands) > 1 && target != "local" {
		return 2, usage("a remote mount source requires a local target")
	}
	if remote == "" {
		remote = "/"
	}
	if err := validateHostOperand("mount", host); err != nil {
		return 2, err
	}
	if runtime.GOOS == "windows" {
		registered, _ := wsl.IsRegistered(host)
		if registered {
			if parsed.has("--no-reconnect") {
				return 2, usage("--no-reconnect requires a direct SSH mount")
			}
			if len(parsed.ssh) != 0 || parsed.has("--read-only") {
				return 2, usage("WSL UNC paths do not support SSH or --read-only mount options")
			}
			unc, err := wsl.MountPath(context.Background(), host, remote)
			if err != nil {
				return 1, err
			}
			printImport(unc)
			return 0, nil
		}
	}
	o := mountOptions{Host: host, Remote: remote, SSH: parsed.ssh, NoReconnect: parsed.has("--no-reconnect"),
		ReadOnly:       parsed.has("--read-only"),
		IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds(), ExposeMountPaths: remote == "/" || remote == "~"}
	if err := validateMountConfig(o); err != nil {
		return 2, err
	}
	record, err := launchMount(context.Background(), o)
	if err != nil {
		debugf("mount launch failed: host=%s error=%v", host, err)
		return 1, fmt.Errorf("mount %s: %w", host, err)
	}
	debugf("mount ready: host=%s mountpoint=%s", host, record.Mountpoint)
	reportResourceStartup(record)
	printImport(record.Mountpoint)
	return 0, nil
}

func localMountSource(path string) (string, bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false, err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", false, err
	}
	if path == "" {
		return home, true, nil
	}
	source, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false, err
	}
	// The RPC home export hides managed directories only at its root.
	if rel, err := filepath.Rel(home, source); err == nil && filepath.IsLocal(rel) {
		if rel == "." {
			return home, true, nil
		}
		first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		if isMountManagementName(first) {
			return "", false, fmt.Errorf("cannot export an ssho management directory")
		}
	}
	if rel, err := filepath.Rel(source, home); err == nil && filepath.IsLocal(rel) {
		return "", false, fmt.Errorf("cannot export an ancestor of the home directory")
	}
	return source, false, nil
}

// A colon before the first path separator qualifies a file endpoint.
func splitMountEndpoint(value string) (string, string, error) {
	if value == "" {
		return "", "", usage("empty file operand; use : to select a local path")
	}
	colon := strings.IndexByte(value, ':')
	slash := strings.IndexAny(value, "/\\")
	drive := colon == 1 && strings.HasPrefix(value[2:], "\\") && ((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z'))
	if colon < 0 || slash >= 0 && slash < colon || drive {
		return "", value, nil
	}
	return splitEndpoint(value)
}

const defaultMountIOTimeout = time.Minute

type mountOptions struct {
	IOTimeoutNanos, StartupTimeoutNanos int64
	Host, Remote                        string
	LocalSource                         string
	SSH                                 []string
	SSHDirectory                        string
	ReadOnly, NoReconnect               bool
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

func (tasks *daemonTasks) runNativeMount(parent context.Context, config resourceConfig, log io.Writer, handoff resourceHandoff,
	prompt func(context.Context, string) ([]byte, error)) (result error) {

	o := *config.Mount
	if err := validateMountConfig(o); err != nil {
		return err
	}
	record := config.resource()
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
	nativeHandoff, err := sshio.PrepareNativeWorkerHandoff(ctx, dest, prompt)
	if err != nil {
		return err
	}
	defer nativeHandoff.Clear()
	if bytes.ContainsAny(nativeHandoff.Secret, "\r\n") {
		return fmt.Errorf("invalid multiline SSH secret")
	}
	reverse := o.LocalSource != ""
	name := "ssho-mount"
	workerOptions := mountWorkerArgs{Managed: true, ReadOnly: o.ReadOnly, NoReconnect: o.NoReconnect}
	if reverse {
		name = "ssho-export"
		workerOptions.Root = o.LocalSource
		workerOptions.ExcludeMountTree = o.ExcludeMountTree
	} else {
		workerOptions.RemoteRoot = o.Remote
	}
	worker, err := nativeWorkerPath(name)
	if err != nil {
		return err
	}
	args, err := workerargs.Append(nativeHandoff.Args, workerOptions)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, worker, args...)
	sys.DetachWorker(cmd)
	cmd.Dir, cmd.Env, cmd.Stderr = config.Directory, config.Env, log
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
	if _, err := input.Write(nativeHandoff.Secret); err != nil {
		return err
	}
	nativeHandoff.Clear()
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
	mount := newRegisteredMount(ctx, o, config.Directory, dest, windows)
	// Closing the command pipe also stops a worker in reconnect backoff.
	if err := handoff(record, mount, input.Close); err != nil {
		return err
	}
	return cmd.Wait()
}

func isMountManagementName(name string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(name, "n") || strings.EqualFold(name, ".ssho")
	}
	return name == "n" || name == ".ssho"
}

type remoteMountPath struct {
	root    string
	windows bool
}

func (p remoteMountPath) Rel(child string) (string, bool) {
	root, child := path.Clean(p.root), path.Clean(child)
	if root == child || p.windows && strings.EqualFold(root, child) {
		return ".", true
	}
	if root == "/" {
		return strings.TrimPrefix(child, "/"), true
	}
	if p.windows {
		if len(child) > len(root) && child[len(root)] == '/' && strings.EqualFold(child[:len(root)], root) {
			return child[len(root)+1:], true
		}
	} else if strings.HasPrefix(child, root+"/") {
		return child[len(root)+1:], true
	}
	return "", false
}

func (p remoteMountPath) Native(relative string) (string, error) {
	name := path.Join(p.root, relative)
	if !p.windows {
		return name, nil
	}
	if unc, ok := strings.CutPrefix(name, "/unc/"); ok {
		return `\\` + strings.ReplaceAll(unc, "/", `\`), nil
	}
	drive, tail, _ := strings.Cut(strings.TrimPrefix(name, "/"), "/")
	if p.root == "/" && len(drive) == 1 && driveLetter(drive[0]) {
		drive = strings.ToUpper(drive) + ":"
	}
	if len(drive) != 2 || drive[1] != ':' || !driveLetter(drive[0]) {
		return "", errors.New("choose a directory on a Windows drive or share")
	}
	return drive + `\` + strings.ReplaceAll(tail, "/", `\`), nil
}

func (p remoteMountPath) Local(mountpoint, relative string) string {
	if p.windows && path.Clean(p.root) == "/" {
		drive, rest, _ := strings.Cut(strings.TrimPrefix(relative, "/"), "/")
		if len(drive) == 2 && drive[1] == ':' && driveLetter(drive[0]) {
			relative = strings.ToLower(drive[:1]) + strings.TrimSuffix("/"+rest, "/")
		}
	}
	return filepath.Join(mountpoint, filepath.FromSlash(relative))
}

func driveLetter(b byte) bool { return b|0x20 >= 'a' && b|0x20 <= 'z' }

// Accept extended Windows mount spellings and resolve bare drive roots.
func mountPath(name string) string {
	if filepath.Separator != '\\' {
		return name
	}
	name = filepath.FromSlash(name)
	const unc = `\\?\UNC\`
	if len(name) >= len(unc) && strings.EqualFold(name[:len(unc)], unc) {
		return `\\` + name[len(unc):]
	}
	if drive, ok := strings.CutPrefix(name, `\\?\`); ok && hasDriveVolume(drive) {
		name = drive
	}
	if len(name) == 2 && hasDriveVolume(name) {
		return name + `\`
	}
	return name
}

var errNoRunningMount = errors.New("path is outside this account's running ssho mounts")

type mountLaunch struct {
	Host, SSHDirectory     string
	Root, Relative         string
	ReadOnly, WindowsPaths bool
	SSH                    []string
	Destination            sshio.Destination
}

type registeredMount struct {
	route mountLaunch
	owner context.Context
}

func newRegisteredMount(owner context.Context, m mountOptions, cwd string, destination sshio.Destination,
	windowsPaths bool) *registeredMount {
	return &registeredMount{
		route: mountLaunch{Host: m.Host, SSHDirectory: cwd, SSH: sshio.RouteArgs(m.SSH),
			Destination: destination, WindowsPaths: windowsPaths},
		owner: owner,
	}
}

func validMountRoot(path string) bool {
	return strings.HasPrefix(path, "/") && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\r\n")
}

func applyMountLaunch(o *shellRequest) error {
	local, err := sys.Abs(mountPath(o.start.directory))
	if err != nil {
		return err
	}
	launch, err := lookupMountedPath(context.Background(), local)
	if err != nil {
		if errors.Is(err, errNoRunningMount) {
			return fmt.Errorf("%q: %w", local, err)
		}
		return err
	}
	directory, err := (remoteMountPath{root: launch.Root, windows: launch.WindowsPaths}).Native(launch.Relative)
	if err != nil {
		return err
	}
	if !sys.ValidStartupPath(directory) {
		return fmt.Errorf("invalid remote startup directory %q", directory)
	}
	info, err := os.Stat(local)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("mounted path %q is not a directory", local)
	}
	o.route.host, o.route.sshDirectory, o.start.directory = launch.Host, launch.SSHDirectory, directory
	o.route.ssh = append(o.route.ssh, launch.SSH...)
	o.route.mountDestination = &launch.Destination
	return nil
}

func lookupMountedPath(ctx context.Context, local string) (mountLaunch, error) {
	daemon, err := existingDaemon()
	if os.IsNotExist(err) {
		return mountLaunch{}, errNoRunningMount
	}
	if err != nil {
		return mountLaunch{}, err
	}
	var launch mountLaunch
	if err := callDaemon(ctx, daemon.DaemonEndpoint, "Mount.Launch", local, &launch); err != nil {
		return mountLaunch{}, err
	}
	if launch.Destination.User == "" {
		return mountLaunch{}, errNoRunningMount
	}
	return launch, nil
}

func (s *daemonTasks) mountLaunch(local string) (mountLaunch, error) {
	var mount *registeredMount
	var relative, root string
	var readOnly bool
	var longest int
	for _, task := range s.resourceTasks() {
		task.mu.Lock()
		active, record := task.mount, task.record
		task.mu.Unlock()
		if active == nil || active.owner.Err() != nil || task.expired() {
			continue
		}
		point := record.Mountpoint
		if len(point) <= longest {
			continue
		}
		rel, err := filepath.Rel(mountPath(point), local)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		readOnly = record.ReadOnly
		longest, mount, relative, root = len(point), active, rel, record.Remote
	}
	if mount == nil || mount.owner.Err() != nil {
		return mountLaunch{}, errNoRunningMount
	}
	launch := mount.route
	if launch.Destination.User == "" {
		return mountLaunch{}, fmt.Errorf("the mount containing %q has no SSH destination", local)
	}
	launch.Root, launch.Relative, launch.ReadOnly = root, filepath.ToSlash(relative), readOnly
	return launch, nil
}

func serveIncomingMount(peer PeerTask, input io.Reader, output, diagnostic io.Writer) error {
	if peer.Kind != "mount" || peer.UID.Kind() != TaskMount {
		return fmt.Errorf("invalid incoming mount identity")
	}
	if err := validateRemoteTask(peer); err != nil {
		return err
	}
	worker, err := nativeWorkerPath("ssho-mount")
	if err != nil {
		return err
	}
	lease, err := openActivity(context.Background(), leaseRequest{Peer: &peer})
	if err != nil {
		return err
	}
	cmd := exec.Command(worker)
	cmd.Stderr = diagnostic
	if _, direct := input.(*os.File); direct {
		cmd.Stdin, cmd.Stdout = input, output
		return runLeasedMount(cmd, lease)
	}
	// On WSL the SSH channel stays open until dispatch returns the exit
	// status. Letting exec.Wait join its copies would deadlock on a silent
	// peer even after the native worker timed out.
	return runChannelMount(cmd, lease, input, output)
}

func runChannelMount(cmd *exec.Cmd, lease net.Conn, input io.Reader, output io.Writer) error {
	in, send, err := os.Pipe()
	if err != nil {
		lease.Close()
		return err
	}
	defer in.Close()
	defer send.Close()
	recv, out, err := os.Pipe()
	if err != nil {
		lease.Close()
		return err
	}
	defer recv.Close()
	defer out.Close()
	cmd.Stdin, cmd.Stdout = in, out
	go func() {
		io.Copy(send, input)
		send.Close()
	}()
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(output, recv)
		recv.Close()
		drained <- err
	}()
	if err := runLeasedMount(cmd, lease); err != nil {
		return err
	}
	out.Close()
	select {
	case err := <-drained:
		return err
	case <-time.After(requestTimeout):
		return fmt.Errorf("mount channel did not drain")
	}
}

func runLeasedMount(cmd *exec.Cmd, lease net.Conn) error {
	defer lease.Close()
	reader, stop, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer stop.Close()
	sys.DetachWorker(cmd)
	handle, err := sys.InheritPipe(cmd, reader)
	if err != nil {
		return err
	}
	cmd.Args = append(cmd.Args, "--stop-pipe", strconv.FormatUint(uint64(handle), 10))
	started, done := make(chan struct{}), make(chan struct{})
	release, _, err := acceptActivityLeaseControl(context.Background(), lease, func() {
		stop.Close()
		<-started
		// Keep the lease through worker shutdown, including filesystem teardown.
		select {
		case <-done:
		case <-time.After(requestTimeout):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	if err != nil {
		return err
	}
	defer release()
	defer close(done)
	err = cmd.Start()
	close(started)
	if err != nil {
		return err
	}
	return cmd.Wait()
}

func (s *daemonTasks) withImportsLocked(source []string) []string {
	var additions []string
	var names []string
	for _, registered := range s.entries {
		task, ok := registered.(*daemonResourceTask)
		if !ok {
			continue
		}
		task.mu.Lock()
		record := task.record
		task.mu.Unlock()
		if record.Host == "" {
			continue
		}
		name := strings.ToUpper(record.Host)
		name = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
				return r
			}
			return '_'
		}, name)
		if name == "" {
			continue
		}
		if name[0] >= '0' && name[0] <= '9' {
			name = "_" + name
		}
		if record.Kind == "tunnel" && record.HostIP != "" {
			if record.Direction == "->" {
				continue
			}
			if record.Remote != "" && record.Remote != "127.0.0.1" {
				name += "_" + strings.ReplaceAll(record.Remote, ".", "_")
			}
			key := name + "_IP"
			if slices.Contains(names, key) {
				continue
			}
			names = append(names, key)
			additions = append(additions, key+"="+record.HostIP)
			continue
		}
		if !record.ExposeMountPaths || record.Mountpoint == "" {
			continue
		}
		names = append(names, name, name+"_HOME")
		additions = append(additions, name+"="+record.Mountpoint)
		if strings.HasPrefix(record.RemoteHome, "/") {
			remote := remoteMountPath{root: record.Remote, windows: record.WindowsPaths}
			if relative, ok := remote.Rel(record.RemoteHome); ok {
				additions = append(additions, name+"_HOME="+remote.Local(record.Mountpoint, relative))
			}
		}
	}
	if len(names) == 0 {
		return source
	}
	env := make([]string, 0, len(source)+len(additions))
	for _, item := range source {
		key, _, _ := strings.Cut(item, "=")
		remove := false
		for _, name := range names {
			if strings.EqualFold(key, name) {
				remove = true
				break
			}
		}
		if !remove {
			env = append(env, item)
		}
	}
	return append(env, additions...)
}
