package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

func runFileBrowser(a cliArguments) (int, error) {
	host := a.operand(0)
	if len(a.operands) > 0 {
		if err := validateHostOperand("lf", host); err != nil {
			return 2, err
		}
	} else if len(a.ssh) > 0 {
		return 2, usage("lf SSH options require a host")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	err := termui.RunLocalConsole(func(c *termui.LocalConsole) error {
		local := termui.LocalFileSelection("", "Files", false)
		local.OpenArchive = copyfs.OpenLocalRead
		local.Lstat = os.Lstat
		local.Mkdir = os.Mkdir
		local.Rename = copyfs.RenameLocal
		run := func(client *copyfs.Client, home string) error {
			var remote *termui.LFOptions
			if client != nil {
				opts := sftpFileSelection(home, "Files", host, false, client)
				opts.Mkdir = client.Mkdir
				opts.Rename = client.Rename
				opts.Lstat = client.Lstat
				remote = &opts
			}
			return c.Browse(ctx, local, remote, termui.BrowseOps{
				Paste: func(ctx context.Context, item termui.BrowseItem, side int, dir string) error {
					return pasteBrowseItem(ctx, client, item, side, dir)
				},
				Shell: func(side int, dir string) error {
					target := "here"
					var ssh []string
					if side == 1 {
						target, ssh = host, a.ssh
						if len(home) > 3 && home[0] == '/' && home[2:4] == ":/" && len(dir) > 3 && dir[0] == '/' && dir[2:4] == ":/" {
							dir = dir[1:]
						}
					}
					_, err := browseCommand("shell", ssh, formatCLIEndpoint(target, dir))
					return err
				},
				Mount: func(remote, local string) error {
					if runtime.GOOS == "windows" {
						// WinFsp creates its directory mountpoint. Start in the selected local parent.
						name := path.Base(remote)
						if files.ValidateName(name) != nil {
							name = "mount"
						}
						input, err := termui.NewLocalInput()
						if err != nil {
							return err
						}
						local, err = readMountApprovalPath(input, filepath.Join(local, name))
						if err = errors.Join(err, input.Close()); err != nil {
							return err
						}
					}
					_, err := executeMount(ftpOptions{Host: host, Remote: remote, Mountpoint: local, SSH: a.ssh, IOTimeoutNanos: defaultMountIOTimeout.Nanoseconds()})
					return err
				},
			})
		}
		if host == "" {
			return run(nil, "")
		}
		return withRemoteFiles(ctx, host, a.ssh, run)
	})
	if errors.Is(err, termui.ErrTerminalRequired) {
		return 1, errors.New("lf requires an interactive terminal; use sshore copy in scripts")
	}
	if errors.Is(err, context.Canceled) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func browseCommand(command string, ssh []string, args ...string) (int, error) {
	if len(ssh) > 0 {
		args = append(append(args, "--ssh"), ssh...)
	}
	return dispatchCLI(command, args)
}
