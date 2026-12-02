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

var errNoRunningMount = errors.New("path is outside this account's running sshore mounts")

type mountStartup struct {
	Alias        string
	WindowsPaths bool
	Destination  sshio.Destination
}

type mountLaunch struct {
	Host, SSHDirectory, Directory string
	Root, Relative                string
	ReadOnly                      bool
	SSH                           []string
	Destination                   sshio.Destination
}

type registeredMount struct {
	route        mountLaunch
	owner        context.Context
	alias        string
	windowsPaths bool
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
		route: mountLaunch{Host: host, SSHDirectory: cwd, SSH: sshio.RouteArgs(ssh), Destination: ready.Destination},
		owner: owner, alias: ready.Alias, windowsPaths: ready.WindowsPaths,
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
	info, err := os.Stat(local)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("mounted path %q is not a directory", local)
	}
	o.host, o.sshDirectory, o.startupDirectory = launch.Host, launch.SSHDirectory, launch.Directory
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
	directory, err := nativeRemoteDirectory(path.Join(root, filepath.ToSlash(relative)), mount.windowsPaths)
	if err != nil {
		return mountLaunch{}, err
	}
	if !shell.ValidStartupPath(directory) {
		return mountLaunch{}, fmt.Errorf("invalid remote startup directory %q", directory)
	}
	launch.Root = root
	launch.Relative, launch.ReadOnly = filepath.ToSlash(relative), readOnly
	launch.Directory = directory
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
