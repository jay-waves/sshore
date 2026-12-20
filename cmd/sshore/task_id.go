package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/jay-waves/sshore/internal/taskid"
)

type TaskID = taskid.TaskID
type TaskKind = taskid.TaskKind

const (
	TaskInvalid = taskid.TaskInvalid
	TaskShell   = taskid.TaskShell
	TaskMount   = taskid.TaskMount
	TaskTunnel  = taskid.TaskTunnel
)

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
