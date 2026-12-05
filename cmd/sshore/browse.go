package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path"
	"strings"
	"unicode"

	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/termui"
)

func runFileBrowser(a cliArguments) (int, error) {
	host := a.operand(0)
	// This process runs one CLI command. Keep stdout for its result and give
	// the picker and interactive programs the terminal on stderr.
	result := os.Stdout
	os.Stdout = os.Stderr
	defer func() { os.Stdout = result }()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	local := termui.LocalFileSelection("")
	local.OpenArchive = copyfs.OpenLocalRead
	var selected string
	var err error
	switch host {
	case "":
		var picked termui.BrowsedDirectory
		picked, err = browseHere(ctx, local)
		selected = picked.Path
	case "::":
		selected, err = browseAttachedClient(ctx, local)
	default:
		err = termui.RunLocalConsole(func(c *termui.LocalConsole) error {
			return withRemoteFiles(ctx, options{host: host, ssh: a.ssh}, remoteServiceRequest{Operation: listFiles}, func(client *copyfs.Client, setup message) error {
				remote := sftpFileSelection(setup.HomeDirectory, host, client)
				picked, err := c.Browse(ctx, local, &remote)
				if err != nil {
					return err
				}
				selected, err = browserResultPath(picked, setup.WindowsPaths)
				return err
			})
		})
	}
	if errors.Is(err, termui.ErrTerminalRequired) {
		return 1, errors.New("lf requires an interactive terminal; use sshore copy in scripts")
	}
	if errors.Is(err, context.Canceled) {
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	return printBrowserDir(result, selected)
}

func browseAttachedClient(ctx context.Context, local termui.LFOptions) (string, error) {
	local.Position = &termui.LFPosition{}
	op := operation{Kind: listFiles, Name: newOpaqueUID()}
	for {
		reply, err := requestApprovalResult(ctx, []operation{op})
		if err != nil {
			return "", err
		}
		if reply.Code != 0 {
			return "", context.Canceled
		}
		if reply.Directory != "" {
			return reply.Directory, nil
		}
		picked, err := browseHere(ctx, local)
		if err != nil || !picked.SwitchHost {
			return picked.Path, err
		}
	}
}

func browseHere(ctx context.Context, options termui.LFOptions) (picked termui.BrowsedDirectory, err error) {
	err = termui.RunLocalConsole(func(c *termui.LocalConsole) error {
		picked, err = c.Browse(ctx, options, nil)
		return err
	})
	return picked, err
}

func browserResultPath(picked termui.BrowsedDirectory, windows bool) (string, error) {
	return nativeRemoteDirectory(picked.Path, windows && !picked.Local)
}

// The Windows SFTP namespace has a virtual root with no native directory.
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

func validBrowserResult(dir string) bool {
	// A result is one line. Reject terminal control characters in directory names.
	return dir != "" && !strings.ContainsFunc(dir, unicode.IsControl) &&
		(path.IsAbs(dir) || strings.HasPrefix(dir, `\\`) || len(dir) >= 3 && dir[1:3] == `:\`)
}

func printBrowserDir(out *os.File, dir string) (int, error) {
	if !validBrowserResult(dir) {
		return 1, errors.New("the selected directory cannot be printed as an absolute path")
	}
	if _, err := fmt.Fprintln(out, dir); err != nil {
		return 1, err
	}
	return 0, nil
}
