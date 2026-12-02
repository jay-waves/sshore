package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/files/mountfs"
	"github.com/jay-waves/sshore/internal/ports"
	"github.com/pkg/sftp/v2/localfs"
)

func serveRemoteRequest(req remoteServiceRequest) error {
	if err := checkPeerVersion(req.Release, "client"); err != nil {
		if req.Operation != "task-stop" && req.Operation != "program" && req.Operation != nativeCopyService {
			_ = writeMessage(os.Stdout, message{Type: "fatal", SoftwareVersion: version, Error: err.Error()})
		}
		return err
	}
	switch req.Operation {
	case "daemon-admin":
		return serveDaemonAdmin(os.Stdin, os.Stdout, req.Mode == "reset")
	case "task-stop":
		reply, err := requestTaskStops(context.Background(), req.TaskIDs)
		if err != nil {
			reply.Error = err.Error()
		}
		return writeControlJSON(os.Stdout, reply)
	case "program", nativeCopyService:
		return serveProgram(req)
	case "shell":
		return serveRemoteShell(req.Mode, req.Name, req.Instance, req.Directory)
	case "cp-agent", "mounted-copy", listFiles:
		return serveRemoteFiles(req.Operation, req.Compression, req.Directory)
	case "mount-agent":
		account, _ := localMachineIdentity()
		return mountfs.Serve(agentStdio(), version, account, remoteFileHome(), nil, beginIncomingMountTask)
	case "listeners":
		rows, err := ports.ReadListenerSnapshot(context.Background())
		if err != nil {
			return err
		}
		return writeControlJSON(os.Stdout, rows)
	case "forward-agent":
		return serveForwardAgent(req.Forward)
	}
	return usage("unknown remote service operation")
}

type stdioPipe struct {
	io.ReadCloser
	io.WriteCloser
	once sync.Once
}

func (p *stdioPipe) Close() error {
	p.once.Do(func() {
		_ = p.ReadCloser.Close()
		_ = p.WriteCloser.Close()
	})
	return nil
}

func agentStdio() *stdioPipe {
	return &stdioPipe{ReadCloser: os.Stdin, WriteCloser: os.Stdout}
}

func serveRemoteFiles(operation, codec, directory string) error {
	// A disconnected SSH client closes stdout while replies may still be queued.
	// Let the write return EPIPE so the copy server can discard its staged files.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)
	stream := agentStdio()
	if codec != "" && codec != files.SnappyFramed {
		return fmt.Errorf("unsupported copy compression %q", codec)
	}
	var tree *copyfs.Server
	if operation == "mounted-copy" {
		native, err := localfs.DecodePath(directory)
		if err != nil || !filepath.IsAbs(native) {
			return fmt.Errorf("invalid mounted copy root %q", directory)
		}
		tree, err = copyfs.NewDirectoryServer(native, true)
		if err != nil {
			return err
		}
		defer tree.Close()
	}
	ready := message{Type: "setup_ready", SoftwareVersion: version, Action: "managed", Compression: codec,
		HomeDirectory: remoteFileHome(), WindowsPaths: runtime.GOOS == "windows"}
	if err := writeMessage(stream, ready); err != nil {
		return err
	}
	sftp := files.SFTPStream(stream, codec != "")
	if tree != nil {
		return tree.Serve(sftp)
	}
	if operation == listFiles {
		return copyfs.ServeBrowser(sftp)
	}
	return copyfs.Serve(sftp)
}

func remoteFileHome() string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	wire, _ := localfs.EncodePath(home)
	return wire
}

func serveForwardAgent(req *ports.Rule) error {
	if req == nil {
		return fmt.Errorf("invalid forward request")
	}
	if err := req.Validate(false); err != nil {
		return err
	}
	serveForward(agentStdio(), *req)
	return nil
}

func serveForward(c io.ReadWriteCloser, rule ports.Rule) {
	published := false
	s, err := rule.Start(context.Background(), false, func(context.Context) (io.ReadWriteCloser, error) {
		published = true
		if err := writeMessage(c, message{Type: "resource_ready", SoftwareVersion: version}); err != nil {
			return nil, err
		}
		return c, nil
	}, func(input io.Reader) error { return watchPeerRecords(input, "forward", nil) })
	if err == nil {
		s.Wait()
	} else if !published {
		_ = writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
	}
}
