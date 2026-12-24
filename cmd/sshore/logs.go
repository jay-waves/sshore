package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	logutil "github.com/jay-waves/sshore/internal/log"
)

var commandDebug bool

func debugf(format string, args ...any) {
	if commandDebug {
		logutil.NewAtLevel(os.Stderr, slog.LevelDebug).Debug(fmt.Sprintf(format, args...))
	}
}

func logDirectory() (string, error) {
	home, err := sshoHomePath()
	if err != nil {
		return "", err
	}
	return prepareStateDir(home, "logs")
}

func openDaemonLog() (*os.File, error) {
	dir, err := logDirectory()
	if err != nil {
		return nil, err
	}
	return logutil.Open(filepath.Join(dir, "daemon.log"))
}

func auditClient(level slog.Level, event string, fields map[string]any) {
	dir, err := logDirectory()
	if err != nil {
		return
	}
	lock, err := lockStateFile(filepath.Join(dir, "client.lock"))
	if err != nil {
		return
	}
	defer lock.Close()
	log, err := logutil.Open(filepath.Join(dir, "client.log"))
	if err != nil {
		return
	}
	defer log.Close()
	logger := logutil.New(log)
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
	case "mount":
		success = "mount_established"
	case "detach":
		success = "shell_detach_accepted"
		if parsed.has("--persist") {
			success = "shell_persist_accepted"
		}
	case "copy-id":
		success = "public_key_authorized"
	case "kill":
		if !parsed.has("--all") {
			success = "tasks_stopped"
		}
	case "shell", "attach":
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
