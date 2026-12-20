package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/tmux"
)

// mountRootContains reports whether child is the same as or below parent.
func mountRootContains(parent, child string, windowsPaths bool) bool {
	parent, child = path.Clean(parent), path.Clean(child)
	if windowsPaths {
		parent, child = strings.ToLower(parent), strings.ToLower(child)
	}
	if parent == "/" {
		return strings.HasPrefix(child, "/")
	}
	return parent == child || parent == "." || strings.HasPrefix(child, parent+"/")
}

func mountMirrorPath(wire string, windows bool) string {
	if windows {
		drive, rest, _ := strings.Cut(strings.TrimPrefix(wire, "/"), "/")
		if len(drive) == 2 && drive[1] == ':' && driveLetter(drive[0]) {
			return "/" + strings.ToLower(drive[:1]) + strings.TrimSuffix("/"+rest, "/")
		}
	}
	return wire
}

func mountWirePath(root, relative string, windows bool) string {
	if windows && root == "/" {
		drive, rest, _ := strings.Cut(strings.TrimPrefix(relative, "/"), "/")
		if len(drive) == 1 && driveLetter(drive[0]) {
			return path.Join("/"+drive+":", rest)
		}
	}
	return path.Join(root, relative)
}

func driveLetter(b byte) bool { return b|0x20 >= 'a' && b|0x20 <= 'z' }

func isMountManagementName(name string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(name, "n") || strings.EqualFold(name, ".ssho")
	}
	return name == "n" || name == ".ssho"
}

var errNoRunningMount = errors.New("path is outside this account's running ssho mounts")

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
}

func newRegisteredMount(owner context.Context, m mountOptions, cwd string, ready mountStartup) *registeredMount {
	return &registeredMount{
		route: mountLaunch{Host: m.Host, SSHDirectory: cwd, SSH: sshio.RouteArgs(m.SSH),
			Destination: ready.Destination, WindowsPaths: ready.WindowsPaths},
		owner: owner,
	}
}

func validMountRoot(path string) bool {
	return strings.HasPrefix(path, "/") && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\r\n")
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
	directory, err := nativeRemoteDirectory(mountWirePath(launch.Root, launch.Relative, launch.WindowsPaths), launch.WindowsPaths)
	if err != nil {
		return err
	}
	if !tmux.ValidStartupPath(directory) {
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
	var launch mountLaunch
	if err := callDaemon(ctx, daemon.daemonEndpoint, "Mount.Launch", local, &launch); err != nil {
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
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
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

// Accept the extended Windows spelling and resolve bare drive roots.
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
