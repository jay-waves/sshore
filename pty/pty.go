// Package pty defines the daemon-facing contract for native terminal workers.
package pty

import (
	"context"
	"io"
)

// Backend binds a route and its authentication policy before dialing.
// WSL, SSH, PlainShell and LocalShell expose the same SSH session operations.
type Backend interface {
	Dial(context.Context) (Connection, error)
}

// Connection belongs to the daemon and survives UI detach.
// Close cancels every channel. Open requests a PTY and awaits acceptance.
type Connection interface {
	Open(context.Context, Terminal) (Session, error)
	io.Closer
}

type Terminal struct {
	Term  string
	Size  Size
	Modes map[uint8]uint32 // SSH terminal opcodes
}

// Validate both axes in [1, 32767] before encoding.
type Size struct {
	Cols, Rows int
}

// Session represents one channel. Start once, with an empty command for
// a shell or a target-shell command for exec. Never retry a lost start.
// Contexts bound individual requests, not the lifetime of a started process.
type Session interface {
	io.ReadWriteCloser
	Start(ctx context.Context, command string) error
	Resize(Size) error
	Signal(name string) error // SSH name without SIG
	CloseWrite() error        // EOF only, keep reading
	// Drain output through EOF before Wait. A nonzero status is a result.
	Wait() (Exit, error)
}

// Both fields unset means the peer closed without reporting an exit.
type Exit struct {
	Status *uint32
	Signal string
}

// ProcessControl is an additional capability of managed connections.
// CGroup (Linux) and JobsControl (Windows) bind the tree at child creation.
// Fail OpenManaged if containment cannot be guaranteed. Never downgrade.
type ProcessControl interface {
	Connection
	OpenManaged(context.Context, Terminal) (ManagedSession, error)
}

// ManagedSession owns descendants even after the shell exits.
// Close kills and releases the tree. Wait only reports the shell exit.
type ManagedSession interface {
	Session
	KillTree() error
	WaitEmpty(context.Context) error
}
