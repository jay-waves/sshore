package main

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sync"

	"github.com/jay-waves/sshore/internal/sys"
	"github.com/rs/zerolog"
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
	name := "daemon.jsonl"
	if _, id := deploymentCoordinates(); id != "" {
		name = fmt.Sprintf("daemon-%s-%s.jsonl", id, version)
	}
	return openAccountLog(filepath.Join(dir, name))
}

// Reuse one Lumberjack cleanup worker per client process.
var clientLog = sync.OnceValues(func() (*lumberjack.Logger, error) {
	dir, err := logDirectory()
	if err != nil {
		return nil, err
	}
	return openAccountLog(filepath.Join(dir, "client.jsonl"))
})

// Close the file before releasing the lock so the next writer rechecks its size.
func auditClient(level zerolog.Level, event string, fields map[string]any) {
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
	logger := zerolog.New(log).With().Timestamp().Str("kind", "audit").Logger()
	logger.WithLevel(level).Fields(fields).Msg(event)
}

func auditCommand(command string, run func() (int, error)) (code int, err error) {
	switch command {
	case "shell", "start", "attach", "detach", "kill", "mount", "forward", "copy", "install", "copy-id":
	default:
		return run()
	}
	auditClient(zerolog.InfoLevel, "command_started", map[string]any{"command": command, "pid": os.Getpid()})
	code, err = run()
	level := zerolog.InfoLevel
	if err != nil || code != 0 {
		level = zerolog.ErrorLevel
	}
	loggedCode := code
	if err != nil && loggedCode == 0 {
		loggedCode = 1
	}
	auditClient(level, "command_finished", map[string]any{"command": command, "pid": os.Getpid(), "exit": loggedCode})
	return code, err
}
