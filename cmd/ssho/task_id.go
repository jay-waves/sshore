package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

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

func resourceTaskKind(kind string) TaskKind {
	switch kind {
	case "mount":
		return TaskMount
	case "tunnel":
		return TaskTunnel
	default:
		return TaskInvalid
	}
}

// TaskRef identifies a task in an inventory that can contain multiple hosts.
type TaskRef struct {
	Host string
	ID   TaskID
}

func validTaskUID(uid string) bool {
	return len(uid) == 8 && strings.Trim(uid, "0123456789abcdef") == ""
}

func taskNumber(uid string) TaskID {
	if !validTaskUID(uid) {
		return 0
	}
	n, _ := strconv.ParseUint(uid, 16, 32)
	return TaskID(n)
}

func newTaskNumber(kind TaskKind) TaskID {
	var random [4]byte
	rand.Read(random[:])
	return TaskID(binary.BigEndian.Uint32(random[:])&^0xf) | TaskID(kind)
}

func validOpaqueUID(uid string) bool {
	return len(uid) == 32 && strings.Trim(uid, "0123456789abcdef") == ""
}

func newOpaqueUID() string {
	var random [16]byte
	rand.Read(random[:])
	return hex.EncodeToString(random[:])
}

// Displayed IDs show all eight characters; selectors may use shorter unique prefixes.
func isShortTaskID(name string) bool { return len(name) >= 6 && isTaskIDPrefix(name) }

func isTaskIDPrefix(name string) bool {
	if len(name) < 2 || len(name) > 8 {
		return false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
