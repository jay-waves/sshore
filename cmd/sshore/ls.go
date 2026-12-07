package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/pkg/sftp/v2"
)

func runLS(parsed cliArguments) (int, error) {
	operand := parsed.operand(0)
	if operand == "" {
		return printLocalDirectory(".")
	}
	host, remotePath, err := splitMountEndpoint(operand)
	if err != nil {
		return 2, err
	}
	if host == "" && (strings.HasPrefix(operand, ".") || strings.HasPrefix(operand, "/") || filepath.IsAbs(operand) || hasDriveVolume(operand)) {
		return printLocalDirectory(operand)
	}
	if host == "" {
		host, remotePath = operand, "."
	}
	if err := validateHostOperand("ls", host); err != nil {
		return 2, err
	}
	return printRemoteDirectory(parsed, host, remotePath)
}

func printLocalDirectory(name string) (int, error) {
	info, err := os.Stat(name)
	if err != nil {
		return 1, err
	}
	if !info.IsDir() {
		_, err := fmt.Fprintln(os.Stdout, cleanText(filepath.Base(name)))
		return 0, err
	}
	entries, err := os.ReadDir(name)
	if err != nil {
		return 1, err
	}
	for _, entry := range entries {
		label := entry.Name()
		if entry.IsDir() {
			label += string(os.PathSeparator)
		}
		if _, err := fmt.Fprintln(os.Stdout, cleanText(label)); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func printRemoteDirectory(parsed cliArguments, host, remotePath string) (int, error) {
	ctx := context.Background()
	connection := sshio.Options{Host: host, Args: parsed.ssh, Confirm: confirmSSHHost, Secret: promptSSHSecret}
	connection = withSSHDiagnostics(connection, os.Stderr, nil)
	client, err := sshio.Dial(ctx, connection)
	if err != nil {
		return 1, err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return 1, err
	}
	defer session.Close()
	in, err := session.StdinPipe()
	if err != nil {
		return 1, err
	}
	out, err := session.StdoutPipe()
	if err != nil {
		return 1, err
	}
	if err := session.RequestSubsystem("sftp"); err != nil {
		return 1, err
	}
	ftp, err := sftp.NewClientPipe(ctx, out, in)
	if err != nil {
		return 1, err
	}
	defer ftp.Close()
	if remotePath == "~" || strings.HasPrefix(remotePath, "~/") {
		// The SFTP session starts in the account's home directory.
		home, err := ftp.RealPath(".")
		if err != nil {
			return 1, err
		}
		if remotePath == "~" {
			remotePath = home
		} else {
			remotePath = path.Join(home, strings.TrimPrefix(remotePath, "~/"))
		}
	}
	if remotePath == "" {
		remotePath = "."
	}
	info, err := ftp.Stat(remotePath)
	if err != nil {
		return 1, err
	}
	if !info.IsDir() {
		_, err := fmt.Fprintln(os.Stdout, cleanText(path.Base(remotePath)))
		return 0, err
	}
	entries, err := ftp.ReadDir(remotePath)
	if err != nil {
		return 1, err
	}
	for _, entry := range entries {
		label := entry.Name()
		if entry.IsDir() {
			label += "/"
		}
		if _, err := fmt.Fprintln(os.Stdout, cleanText(label)); err != nil {
			return 1, err
		}
	}
	return 0, nil
}
