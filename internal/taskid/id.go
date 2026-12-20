package taskid

import "fmt"

// TaskID identifies a task within its owning account daemon.
type TaskID uint32

type TaskKind uint8

const (
	TaskInvalid TaskKind = iota
	TaskShell
	_ // Reserved for former run IDs.
	TaskMount
	TaskTunnel
)

func (id TaskID) Kind() TaskKind { return TaskKind(id & 0xf) }

func (kind TaskKind) String() string {
	switch kind {
	case TaskShell:
		return "shell"
	case TaskMount:
		return "mount"
	case TaskTunnel:
		return "tunnel"
	default:
		return "invalid"
	}
}

func (id TaskID) String() string {
	if id == 0 {
		return ""
	}
	return fmt.Sprintf("%08x", uint32(id))
}
