//go:build linux || windows

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/pkg/sftp/v2/localfs"
)

func requestOperations(ops []operation) (int, error) {
	for i := range ops {
		if ops[i].Path != "" {
			if !filepath.IsAbs(ops[i].Path) {
				return 1, fmt.Errorf("expected absolute operation path")
			}
			wire, err := localfs.EncodePath(ops[i].Path)
			if err != nil {
				return 1, err
			}
			ops[i].Path = wire
		}
	}
	if err := validateOperations(ops); err != nil {
		return 1, err
	}
	sock := os.Getenv("SSHORE_SOCKET")
	if sock == "" {
		return 1, fmt.Errorf("run this command inside an sshore shell")
	}
	c, err := dialHostedTask(context.Background(), sock, requestTimeout)
	if err != nil {
		return 1, err
	}
	defer c.Close()
	// Dial bounds setup and the request write. Human review and transfer may take longer.
	_ = c.SetReadDeadline(time.Time{})
	if err = writeMessage(c, message{Type: "approval_request", SoftwareVersion: version, Operations: ops}); err != nil {
		return 1, err
	}
	m, err := readMessage(c)
	if err != nil {
		return 1, err
	}
	if err = checkPeerVersion(m.SoftwareVersion, "approval host"); err != nil {
		return 1, err
	}
	if m.Type != "approval_result" || m.Code != 0 && m.Code != 1 {
		return 1, fileResponseError(m)
	}
	if m.Code == 0 && ops[0].Kind == listFiles {
		return printBrowserDir(os.Stdout, m.Directory)
	}
	return m.Code, nil
}

func (s *shellTask) requestApproval(c net.Conn, m message) error {
	if err := checkPeerVersion(m.SoftwareVersion, "requesting helper"); err != nil {
		return err
	}
	if err := validateOperations(m.Operations); err != nil {
		return err
	}
	scope, cancel := context.WithCancel(context.Background())
	defer cancel()
	grant := &resourceApproval{
		id: newTaskUID(), operations: slices.Clone(m.Operations), scope: scope, cancel: cancel,
		exactPorts: m.Operations[0].Kind == "forward" && len(m.Operations) > 1,
	}
	for i := range grant.operations {
		grant.operations[i].LocalHint = ""
	}
	err := s.session.Inspect(func(state tmux.Snapshot) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		grant.source = s.frontends[state.Active]
		if state.Stopping || grant.source == nil || !grant.source.canApprove {
			return fmt.Errorf("no attached client available for approval")
		}
		if s.resourceApproval != nil {
			return fmt.Errorf("another approval is in progress")
		}
		s.resourceApproval = grant
		return nil
	})
	if err != nil {
		return err
	}
	defer s.withdrawApproval(grant)
	m.ApprovalID = grant.id
	m.WindowsPaths = runtime.GOOS == "windows"
	if err := grant.source.controlMessage(m); err != nil {
		return err
	}
	// EOF on the original invocation withdraws its request, even while the origin is reviewing it.
	helperClosed := make(chan struct{})
	go func() {
		var b [1]byte
		_, _ = c.Read(b[:])
		close(helperClosed)
	}()
	select {
	case <-helperClosed:
		return nil
	case <-s.session.Done():
		return fmt.Errorf("requesting shell exited")
	case <-scope.Done():
		reply := message{Type: "approval_result", SoftwareVersion: version}
		if !grant.succeeded {
			reply.Code = 1
		} else if m.Operations[0].Kind == listFiles {
			if validBrowserResult(grant.selectedDir) {
				reply.Directory = grant.selectedDir
			} else {
				reply.Code = 1
			}
		}
		return writeMessage(c, reply)
	}
}

// The authenticated file endpoint serves one operation after its approval check.
func approvedRemoteTransfer(st net.Conn, m message) error {
	op := m.Operations[0]
	if m.Compression != "" && m.Compression != files.SnappyFramed {
		return fmt.Errorf("unsupported approved copy compression %q", m.Compression)
	}
	nativePath, err := localfs.DecodePath(op.Path)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(nativePath) {
		return fmt.Errorf("invalid absolute operation path")
	}
	if op.Recursive {
		if m.Size != 0 || m.FileName != "" {
			return fmt.Errorf("unexpected metadata for directory transfer")
		}
		backend, err := copyfs.NewDirectoryServer(nativePath, op.Kind == "upload")
		if err != nil {
			return err
		}
		return serveApprovedCopy(st, backend, m.Compression)
	}
	switch op.Kind {
	case "download":
		source, err := copyfs.OpenSource(nativePath)
		if err != nil {
			return err
		}
		if source.Name() != op.Name || source.Size() != op.Size {
			source.Close()
			return fmt.Errorf("remote file metadata changed; request again")
		}
		return serveApprovedCopy(st, copyfs.NewSourceServer(source), m.Compression)
	case "upload":
		if err := files.ValidateName(m.FileName); err != nil {
			return err
		}
		if m.Size < 0 {
			return fmt.Errorf("invalid upload size")
		}
		info, err := os.Stat(nativePath)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("upload destination must be a directory")
		}
		return serveApprovedCopy(st, copyfs.NewTargetServer(filepath.Join(nativePath, m.FileName), m.Size), m.Compression)
	default:
		return fmt.Errorf("invalid transfer kind")
	}
}

func serveApprovedCopy(st net.Conn, backend *copyfs.Server, codec string) error {
	defer backend.Close()
	if err := writeMessage(st, message{Type: "resource_ready", SoftwareVersion: version, Compression: codec}); err != nil {
		return err
	}
	_ = backend.Serve(files.SFTPStream(st, codec != ""))
	return nil
}
