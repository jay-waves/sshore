//go:build linux || windows

package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/archivefs"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/pkg/sftp/v2/localfs"
)

func requestOperations(ops []operation) error {
	for i := range ops {
		if ops[i].Path != "" {
			if !filepath.IsAbs(ops[i].Path) {
				return fmt.Errorf("expected absolute operation path")
			}
			wire, err := localfs.EncodePath(ops[i].Path)
			if err != nil {
				return err
			}
			ops[i].Path = wire
		}
	}
	if err := validateOperations(ops); err != nil {
		return err
	}
	sock := os.Getenv("SSHORE_SOCKET")
	if sock == "" {
		return fmt.Errorf("run this command inside an sshore shell")
	}
	c, err := dialHostedTask(context.Background(), sock, requestTimeout)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * requestTimeout))
	if err = writeMessage(c, message{Type: "approval_request", SoftwareVersion: version, Operations: ops}); err != nil {
		return err
	}
	m, err := readMessage(c)
	if err != nil {
		return err
	}
	if err = checkPeerVersion(m.SoftwareVersion, "approval host"); err != nil {
		return err
	}
	if m.Type != "approval_handoff" {
		return fileResponseError(m)
	}
	return nil
}

func attachmentApprovalCommand(p *attachment, m message) error {
	switch m.Type {
	case "approval_handoff", "approval_rejected":
		p.approvals.reply(m)
	default:
		return fmt.Errorf("unexpected control message: %s", m.Type)
	}
	return nil
}

func (s *shellTask) requestApproval(c net.Conn, m message) error {
	if err := checkPeerVersion(m.SoftwareVersion, "requesting helper"); err != nil {
		return err
	}
	if err := validateOperations(m.Operations); err != nil {
		return err
	}
	p := s.frontend(s.session.Snapshot().Active)
	if p == nil {
		return fmt.Errorf("no attached client")
	}
	return p.requestApproval(c, m, func(id string) error {
		if !validRequestID(id) {
			return fmt.Errorf("invalid approval handoff")
		}
		for i := range m.Operations {
			m.Operations[i].LocalHint = ""
		}
		return s.session.Inspect(func(state tmux.Snapshot) error {
			if state.Active != p.Attachment || state.Stopping {
				return fmt.Errorf("source attachment changed")
			}
			s.mu.Lock()
			s.resourceApproval = resourceApproval{
				id: id, operations: m.Operations,
				mirroredBatch: m.Operations[0].Kind == "forward" && len(m.Operations) > 1,
			}
			s.mu.Unlock()
			return nil
		})
	})
}

// The authenticated file endpoint serves one operation after its approval check.
func approvedRemoteTransfer(st net.Conn, m message) error {
	op := m.Operations[0]
	nativePath, err := localfs.DecodePath(op.Path)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(nativePath) {
		return fmt.Errorf("invalid absolute operation path")
	}
	if op.Recursive {
		if m.FileName != "" || m.Size != 0 {
			return fmt.Errorf("unexpected metadata for directory transfer")
		}
		backend, err := copyfs.NewDirectoryServer(nativePath, op.Kind == "upload")
		if err != nil {
			return err
		}
		return serveApprovedCopy(st, backend)
	}
	switch op.Kind {
	case "download":
		if op.Member != "" {
			return serveArchiveDownload(st, nativePath, op)
		}
		source, err := copyfs.OpenSource(nativePath)
		if err != nil {
			return err
		}
		if source.Name() != op.Name || source.Size() != op.Size {
			source.Close()
			return fmt.Errorf("remote file metadata changed; request again")
		}
		return serveApprovedCopy(st, copyfs.NewSourceServer(source))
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
		return serveApprovedCopy(st, copyfs.NewTargetServer(filepath.Join(nativePath, m.FileName), m.Size))
	default:
		return fmt.Errorf("invalid transfer kind")
	}
}

func serveApprovedCopy(st net.Conn, backend *copyfs.Server) error {
	defer backend.Close()
	if err := writeMessage(st, message{Type: "resource_ready", SoftwareVersion: version}); err != nil {
		return err
	}
	_ = backend.Serve(st)
	return nil
}

// The helper and attachment remain connected until the local client accepts the handoff.
func (p *attachment) requestApproval(c net.Conn, m message, complete func(string) error) error {
	token := rand.Text()
	responses, err := p.approvals.open(token)
	if err != nil {
		return err
	}
	defer p.approvals.remove(token)
	timer := time.NewTimer(requestTimeout)
	defer timer.Stop()
	m.Token = token
	if err := p.controlMessage(m); err != nil {
		return err
	}
	helperDone := make(chan error, 1)
	go func() {
		var unexpected [1]byte
		_, err := io.ReadFull(c, unexpected[:])
		helperDone <- err
	}()
	cancel := func(err error) error {
		_ = p.controlMessage(message{Type: "approval_cancelled", Token: token})
		return err
	}
	var reply message
	select {
	case reply = <-responses:
	case <-p.Done():
		return io.ErrClosedPipe
	case <-helperDone:
		return cancel(io.ErrClosedPipe)
	case <-timer.C:
		return cancel(fmt.Errorf("approval request timed out"))
	}
	if reply.Type != "approval_handoff" {
		return fileResponseError(reply)
	}
	select {
	case <-p.Done():
		return io.ErrClosedPipe
	case <-helperDone:
		return cancel(io.ErrClosedPipe)
	default:
	}
	_ = c.SetWriteDeadline(time.Now().Add(requestTimeout))
	if err := writeMessage(c, message{Type: "approval_handoff", SoftwareVersion: version}); err != nil {
		return cancel(err)
	}
	// The remote invocation owns its connection. Wait until it has received
	// the handoff and closed before the frontend detaches and switches screens.
	select {
	case err := <-helperDone:
		if err != io.EOF {
			return cancel(fmt.Errorf("approval helper did not close its request"))
		}
	case <-p.Done():
		return io.ErrClosedPipe
	case <-timer.C:
		return cancel(fmt.Errorf("approval request timed out"))
	}
	if err := complete(reply.ApprovalID); err != nil {
		return cancel(err)
	}
	return p.controlMessage(message{Type: "approval_ack", Token: token})
}

// Materialize only the approved member for SFTP random reads. Keep the private
// file alive for the transfer, including when the requesting lf has already exited.
func serveArchiveDownload(st net.Conn, name string, op operation) error {
	source, size, err := copyfs.OpenLocalArchive(name)
	if err != nil {
		return err
	}
	defer source.Close()
	a, err := archivefs.Index(context.Background(), filepath.Base(name), source, size)
	if err != nil {
		return err
	}
	member, err := a.Member(op.Member)
	if err != nil {
		return err
	}
	if member.Size >= 0 && member.Size != op.Size {
		return fmt.Errorf("archive member size changed")
	}
	r, err := member.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	dir, err := os.MkdirTemp("", "sshore-approved-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	target := filepath.Join(dir, op.Name)
	if err := copyfs.SaveNew(context.Background(), target, r, op.Size); err != nil {
		return err
	}
	f, err := copyfs.OpenSource(target)
	if err != nil {
		return err
	}
	return serveApprovedCopy(st, copyfs.NewSourceServer(f))
}
