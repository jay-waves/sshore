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
	"golang.org/x/term"
)

func runFileBrowser(a cliArguments) (int, error) {
	host := a.operand(0)
	if host == "" && os.Getenv("SSHORE_SOCKET") != "" {
		if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stderr.Fd())) {
			return 1, errors.New("lf requires an interactive terminal; use sshore copy in scripts")
		}
		dir, err := os.Getwd()
		if err != nil {
			return 1, err
		}
		return requestOperations([]operation{{Kind: listFiles, Path: dir}})
	}
	var selectedDir string
	// This process runs one CLI command. Keep stdout for its result and give
	// the picker, authentication prompts and any editor the terminal on stderr.
	result := os.Stdout
	os.Stdout = os.Stderr
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	err := termui.RunLocalConsole(func(c *termui.LocalConsole) error {
		local := termui.LocalFileSelection("")
		local.OpenArchive = copyfs.OpenLocalRead
		if host == "" {
			picked, err := c.Browse(ctx, local, nil, nil)
			selectedDir = picked.Path
			return err
		}
		return withRemoteFiles(ctx, host, a.ssh, listFiles, func(client *copyfs.Client, setup message) error {
			remote := sftpFileSelection(setup.HomeDirectory, host, client)
			picked, err := c.Browse(ctx, local, &remote, nil)
			if err != nil {
				return err
			}
			selectedDir, err = browserResultPath(picked, setup.WindowsPaths)
			return err
		})
	})
	if errors.Is(err, termui.ErrTerminalRequired) {
		return 1, errors.New("lf requires an interactive terminal; use sshore copy in scripts")
	}
	if errors.Is(err, context.Canceled) {
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	return printBrowserDir(result, selectedDir)
}

// The Windows SFTP namespace has a virtual root with no native directory.
func browserResultPath(picked termui.BrowsedDirectory, windows bool) (string, error) {
	if picked.Local || !windows {
		return picked.Path, nil
	}
	if unc, ok := strings.CutPrefix(picked.Path, "/unc/"); ok {
		return `\\` + strings.ReplaceAll(unc, "/", `\`), nil
	}
	drive, tail, _ := strings.Cut(strings.TrimPrefix(picked.Path, "/"), "/")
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
