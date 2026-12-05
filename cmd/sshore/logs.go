package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"sync"

	"github.com/jay-waves/sshore/internal/sys"
	"gopkg.in/natefinch/lumberjack.v2"
)

func logDirectory() (string, error) {
	account, err := user.Current()
	if err != nil {
		return "", err
	}
	return prepareStateDir(filepath.Join(account.HomeDir, ".sshore"), "logs")
}

// The caller holds the corresponding account lock while using this writer.
func openAccountLog(path string) (*lumberjack.Logger, error) {
	if err := sys.EnsurePrivateStatePath(path, false); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return &lumberjack.Logger{
		Filename: path, MaxSize: 1, MaxBackups: 1,
	}, nil
}

func openDaemonLog() (*lumberjack.Logger, error) {
	dir, err := logDirectory()
	if err != nil {
		return nil, err
	}
	name := "daemon.log"
	if _, id := deploymentCoordinates(); id != "" {
		name = fmt.Sprintf("daemon-%s-%s.log", id, version)
	}
	return openAccountLog(filepath.Join(dir, name))
}

// Reuse one Lumberjack cleanup worker per client process.
var clientLog = sync.OnceValues(func() (*lumberjack.Logger, error) {
	dir, err := logDirectory()
	if err != nil {
		return nil, err
	}
	return openAccountLog(filepath.Join(dir, "client.log"))
})

// Close the file before releasing the lock so the next writer rechecks its size.
func auditClient(level slog.Level, event string, fields map[string]any) {
	log, err := clientLog()
	if err != nil {
		return
	}
	lock, err := lockStateFile(filepath.Join(filepath.Dir(log.Filename), "client.lock"))
	if err != nil {
		return
	}
	defer lock.Close()
	defer log.Close()
	logger := newLogger(log)
	args := make([]any, 0, len(fields)*2)
	for key, value := range fields {
		args = append(args, key, value)
	}
	logger.Log(context.Background(), level, event, args...)
}

func auditAction(event, command string) {
	auditClient(slog.LevelInfo, event, map[string]any{"cmd": command, "pid": os.Getpid()})
}

func auditCommand(parsed cliArguments, run func() (int, error)) (int, error) {
	command := parsed.command
	var success string
	switch command {
	case "copy":
		success = "files_copied"
	case "mount":
		success = "mount_established"
	case "forward":
		success = "forward_established"
	case "detach":
		success = "shell_detach_accepted"
	case "copy-id":
		success = "public_key_authorized"
	case "install":
		// The installer invokes --apply to publish the release.
		if parsed.has("--apply") {
			success = "release_installed"
		}
	case "kill":
		if !parsed.has("--all") {
			success = "tasks_stopped"
		}
	case "shell", "start", "attach":
		// Attachment readiness and program completion are reported at their source.
	default:
		return run()
	}
	code, err := run()
	if err == nil && code == 0 {
		if success != "" {
			auditAction(success, command)
		}
		return code, err
	}
	loggedCode := code
	if loggedCode == 0 {
		loggedCode = 1
	}
	auditClient(slog.LevelError, "command_failed", map[string]any{"cmd": command, "pid": os.Getpid(), "exit": loggedCode})
	return code, err
}
