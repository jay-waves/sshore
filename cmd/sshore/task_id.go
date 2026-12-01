package main

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
)

func canonicalTaskUID(key string) string {
	kind, uid, ok := strings.Cut(key, ":")
	if ok && (kind == "task" || kind == "peer-task") && validTaskUID(uid) {
		return uid
	}
	return ""
}

func canonicalTaskCode(key string) string {
	return shortTaskUID(canonicalTaskUID(key))
}

func validTaskUID(uid string) bool {
	return len(uid) == 32 && strings.Trim(uid, "0123456789abcdef") == ""
}

func newTaskUID() string {
	var random [16]byte
	rand.Read(random[:])
	return hex.EncodeToString(random[:])
}

// shortTaskUID returns the display prefix of a UID, or empty for a missing UID.
func shortTaskUID(uid string) string {
	return uid[:min(6, len(uid))]
}

func taskKey(uid string) string {
	if !validTaskUID(uid) {
		return ""
	}
	return "task:" + uid
}

// Displayed IDs stay six characters; selectors may use shorter unique prefixes.
func isShortTaskID(name string) bool { return len(name) >= 6 && isTaskIDPrefix(name) }

func isTaskIDPrefix(name string) bool {
	if len(name) < 2 || len(name) > 32 {
		return false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
