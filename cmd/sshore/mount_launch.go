package main

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/shell"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
)

const daemonMountLaunchRoute = "/resources/mount-launch"
const daemonPrepareHostMountRoute = "/resources/prepare-host-mount"

var errNoRunningMount = errors.New("path is outside this account's running ssho mounts")

func prepareHostMount(ctx context.Context, id TaskID, hostname, address, root string, windowsPaths bool) error {
	daemon, err := existingDaemonRecord()
	if err != nil {
		return err
	}
	var reply resourceReply
	request := hostMountRequest{ID: id, Hostname: hostname, Address: address, Root: root, WindowsPaths: windowsPaths}
	if err := daemonJSON(ctx, daemon, daemonPrepareHostMountRoute, request, &reply); err != nil {
		return err
	}
	if reply.Error != "" {
		return errors.New(reply.Error)
	}
	return nil
}

// Windows SFTP paths use a virtual root for drive letters and UNC shares.
func nativeRemoteDirectory(dir string, windows bool) (string, error) {
	if !windows {
		return dir, nil
	}
	if unc, ok := strings.CutPrefix(dir, "/unc/"); ok {
		return `\\` + strings.ReplaceAll(unc, "/", `\`), nil
	}
	drive, tail, _ := strings.Cut(strings.TrimPrefix(dir, "/"), "/")
	if len(drive) != 2 || drive[1] != ':' {
		return "", errors.New("choose a directory on a Windows drive or share")
	}
	return drive + `\` + strings.ReplaceAll(tail, "/", `\`), nil
}

type mountStartup struct {
	Alias        string
	WindowsPaths bool
	Destination  sshio.Destination
}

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
	alias string
}

func newRegisteredMount(owner context.Context, m ftpOptions, cwd string, ready mountStartup) *registeredMount {
	host, ssh := m.Host, m.SSH
	if root := m.Connection; root != nil {
		// Approval hops are same-host shell routes. A new launch uses the
		// independently authenticated SSH connection that reached that host.
		for root.Parent != nil {
			root = root.Parent
		}
		host, ssh, cwd = root.Host, root.SSH, root.Directory
	}
	return &registeredMount{
		route: mountLaunch{Host: host, SSHDirectory: cwd, SSH: sshio.RouteArgs(ssh),
			Destination: ready.Destination, WindowsPaths: ready.WindowsPaths},
		owner: owner, alias: ready.Alias,
	}
}

func applyMountLaunch(o *options) error {
	local, err := sys.Abs(mountPath(o.startupDirectory))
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
	directory, err := nativeRemoteDirectory(path.Join(launch.Root, launch.Relative), launch.WindowsPaths)
	if err != nil {
		return err
	}
	if !shell.ValidStartupPath(directory) {
		return fmt.Errorf("invalid remote startup directory %q", directory)
	}
	info, err := os.Stat(local)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("mounted path %q is not a directory", local)
	}
	o.host, o.sshDirectory, o.startupDirectory = launch.Host, launch.SSHDirectory, directory
	o.ssh = append(o.ssh, launch.SSH...)
	o.mountDestination = &launch.Destination
	return nil
}

func lookupMountedPath(ctx context.Context, local string) (mountLaunch, error) {
	daemon, err := existingDaemonRecord()
	if os.IsNotExist(err) {
		return mountLaunch{}, errNoRunningMount
	}
	if err != nil {
		return mountLaunch{}, err
	}
	var launch *mountLaunch
	if err := daemonJSON(ctx, daemon, daemonMountLaunchRoute, local, &launch); err != nil {
		return mountLaunch{}, err
	}
	if launch == nil {
		return mountLaunch{}, errNoRunningMount
	}
	return *launch, nil
}

func (s *daemonTasks) serveMountLaunch(w http.ResponseWriter, r *http.Request) {
	var local string
	if !readDaemonBody(w, r, &local) {
		return
	}
	if !filepath.IsAbs(local) {
		http.Error(w, "mount lookup requires an absolute path", http.StatusBadRequest)
		return
	}
	launch, err := s.mountLaunch(local)
	if errors.Is(err, errNoRunningMount) {
		_ = json.MarshalWrite(w, (*mountLaunch)(nil))
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	_ = json.MarshalWrite(w, launch)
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
		for _, point := range []string{record.Mountpoint, active.alias} {
			if len(point) <= longest {
				continue
			}
			rel, err := filepath.Rel(mountPath(point), local)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			readOnly = record.ReadOnly
			longest, mount, relative, root = len(point), active, rel, record.Remote
		}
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

// Windows drive mounts publish the drive letter and their WinFsp share. Accept
// an extended Windows spelling when it names either of those native paths.
func mountPath(name string) string {
	if filepath.Separator == '\\' {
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
	}
	return name
}
