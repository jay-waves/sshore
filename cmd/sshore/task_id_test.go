package main

import (
	"strings"
	"testing"
)

func TestStoredKeysAndUserPrefixes(t *testing.T) {
	uid := newTaskUID()
	for _, key := range []string{taskKey(uid), "peer-task:" + uid} {
		if canonicalTaskUID(key) != uid || canonicalTaskCode(key) != uid[:6] {
			t.Fatalf("identity lost for stored key %q", key)
		}
	}
	if validTaskUID(strings.Repeat("A", 32)) || !isTaskIDPrefix("AF") || isShortTaskID("AF") || !isShortTaskID("ABCDEF") {
		t.Fatal("stored UIDs require lowercase, selectors accept uppercase from two characters")
	}
	if canonicalTaskUID("local:previous") != "" || canonicalTaskCode("local:previous") != "" {
		t.Fatal("only registered task keys have a UID and display prefix")
	}
}
