package main

import (
	"strings"
	"testing"

	json "encoding/json/v2"
)

func TestTaskIDRepresentation(t *testing.T) {
	id := newTaskNumber()
	label := id.String()
	if len(label) != 8 || label[0] == '0' || taskNumber(label) != id || taskNumber(strings.Repeat("A", 8)) != 0 {
		t.Fatalf("invalid displayed task ID %q", label)
	}
	if !isTaskIDPrefix("AF") || isShortTaskID("AF") || !isShortTaskID("ABCDEF") {
		t.Fatal("selectors accept uppercase prefixes from two characters")
	}
	// JSON has numeric IDs even though user-facing text uses hexadecimal.
	const example TaskID = 0xab123456
	wire, err := json.Marshal(sessionTarget{Name: "shell", Instance: example})
	if err != nil || string(wire) != `{"name":"shell","instance":2870096982}` {
		t.Fatalf("session target encoded as %s (%v)", wire, err)
	}
}

func TestTaskSelectorRejectsSameIDOnDifferentHosts(t *testing.T) {
	const id TaskID = 0xab123456
	rows := []selectedTask{
		{Name: "work-shell", Ref: TaskRef{Host: "work", ID: id}},
		{Name: "home-shell", Ref: TaskRef{Host: "home", ID: id}},
	}
	if _, err := matchTask(id.String(), rows); err == nil {
		t.Fatal("an unqualified ID matched across multiple hosts")
	}
}
