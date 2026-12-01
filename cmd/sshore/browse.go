package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path"
	"strings"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

type browseLocation struct{ host, dir string }

func (loc browseLocation) endpoint() string {
	return formatCLIEndpoint(loc.host, loc.dir)
}

func parseBrowseLocations(a cliArguments) (source, peer browseLocation, err error) {
	source.host = "here"
	switch len(a.operands) {
	case 1:
		source.host = a.operand(0)
		if err := validateHostOperand(a.command, source.host); err != nil {
			return source, peer, usage("use %s [HOST] or specify both endpoints", a.command)
		}
	case 2:
		source.host, source.dir, err = splitEndpoint(a.operand(0))
		if err != nil {
			return source, peer, err
		}
		peer.host, peer.dir, err = splitEndpoint(a.operand(1))
		if err != nil {
			return source, peer, err
		}
		if (source.host == "here") == (peer.host == "here") {
			return source, peer, usage("%s requires one local endpoint and one peer", a.command)
		}
		if a.command == "lp" && (source.dir != "" || peer.dir != "") {
			return source, peer, usage("lp endpoints take no value after the colon")
		}
		attached := os.Getenv("SSHORE_SOCKET") != ""
		if attached != (peer.host == "origin") {
			return source, peer, usage("%s pairs use : and :: inside an attached shell, or : and an SSH host outside it", a.command)
		}
	}
	if source.host == "origin" {
		return source, peer, usage("browse here or an SSH host")
	}
	if source.host == "here" && (peer.host == "" || peer.host == "origin") && len(a.ssh) > 0 {
		return source, peer, usage("this browser has no SSH host for the SSH options")
	}
	return source, peer, nil
}

func runFileBrowser(a cliArguments) (int, error) {
	loc, peer, err := parseBrowseLocations(a)
	if err != nil {
		return 2, err
	}
	var selection termui.BrowseSelection
	var windowsHost bool
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	err = termui.RunLocalConsole(func(c *termui.LocalConsole) error {
		pick := func(opts termui.LFOptions) error {
			var err error
			selection, err = c.Browse(ctx, opts, peer.host != "")
			if err != nil {
				return err
			}
			if selection.CloseArchive != nil {
				defer selection.CloseArchive()
			}
			if err := peer.choosePath(ctx, c, selection, a.ssh); err != nil {
				return err
			}
			if selection.Member == nil {
				return nil
			}
			if err := c.Close(); err != nil {
				return err
			}
			return copyBrowseMember(ctx, peer, selection, a.ssh)
		}
		const title = "Files"
		if loc.host == "here" {
			dir, err := sys.Abs(cmp.Or(loc.dir, "."))
			if err != nil {
				return err
			}
			opts := termui.LocalFileSelection(dir, title, false)
			opts.OpenArchive = copyfs.OpenLocalArchive
			return pick(opts)
		}
		return withRemoteFiles(ctx, loc.host, a.ssh, func(client *copyfs.Client, home string) error {
			windowsHost = len(home) > 3 && home[0] == '/' && home[2:4] == ":/"
			if windowsHost && len(loc.dir) > 2 && loc.dir[1] == ':' {
				loc.dir = "/" + strings.ReplaceAll(loc.dir, `\`, "/")
			}
			dir, err := files.ExpandRemoteHome(cmp.Or(loc.dir, "~"), home)
			if err != nil {
				return err
			}
			if !path.IsAbs(dir) {
				dir = path.Join(home, dir)
			}
			return pick(sftpFileSelection(dir, title, loc.host, false, client))
		})
	})
	if errors.Is(err, context.Canceled) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	if selection.Member != nil {
		return 0, nil
	}
	selected := selection.Path
	source := formatCLIEndpoint(loc.host, selected)
	switch selection.Action {
	case termui.BrowseShell:
		if loc.host == "here" {
			return browseCommand("shell", nil, source)
		}
		// Windows SFTP exposes drive paths with a leading slash.
		if windowsHost && len(selected) > 3 && selected[0] == '/' && selected[2] == ':' && selected[3] == '/' {
			source = formatCLIEndpoint(loc.host, selected[1:])
		}
		return browseCommand("shell", a.ssh, source)
	case termui.BrowseMount:
		if loc.host != "here" || peer.host == "origin" {
			return browseCommand("mount", a.ssh, source, peer.endpoint())
		}
		return browseCommand("mount", a.ssh, peer.endpoint(), source)
	case termui.BrowseCopy:
		args := []string{source, peer.endpoint()}
		if selection.IsDir {
			args = append(args, "-r")
		}
		return browseCommand("copy", a.ssh, args...)
	}
	return 1, fmt.Errorf("unknown file action")
}

// choosePath resolves an omitted peer endpoint while the standalone browser owns the console.
func (peer *browseLocation) choosePath(ctx context.Context, c *termui.LocalConsole, selection termui.BrowseSelection, ssh []string) error {
	if peer.dir != "" || peer.host == "origin" {
		return nil
	}
	switch selection.Action {
	case termui.BrowseMount:
		// An empty local mountpoint is auto-assigned.
		if peer.host == "here" {
			return nil
		}
	case termui.BrowseCopy:
		if peer.host == "here" {
			picker := termui.LocalFileSelection("", "Choose download destination", true)
			picker.Manual = !selection.IsDir
			name, err := c.PickLF(ctx, picker)
			peer.dir = name
			if errors.Is(err, termui.ErrLFManual) {
				input, err := newLocalInput()
				if err != nil {
					return err
				}
				peer.dir, err = readCopyPath(input, "Save as: ", func(p string) (string, error) { return copyfs.DownloadDestination(p, path.Base(selection.Path)) })
				return errors.Join(err, input.Close())
			}
			return err
		}
	default:
		return nil
	}
	title := "Choose upload destination"
	if selection.Action == termui.BrowseMount {
		title = "Mount directory"
	}
	return withRemoteFiles(ctx, peer.host, ssh, func(client *copyfs.Client, home string) error {
		name, err := c.PickLF(ctx, sftpFileSelection(home, title, peer.host, true, client))
		peer.dir = name
		return err
	})
}

func browseCommand(command string, ssh []string, args ...string) (int, error) {
	if len(ssh) > 0 {
		args = append(append(args, "--ssh"), ssh...)
	}
	return dispatchCLI(command, args)
}
