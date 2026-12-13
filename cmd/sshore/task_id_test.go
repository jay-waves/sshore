package main

import (
	"strings"
	"testing"

	json "encoding/json/v2"
)

func TestTaskIDRepresentation(t *testing.T) {
	for kind, example := range map[TaskKind]TaskID{TaskShell: 0xa3f819c1, TaskMount: 0xd839ef13, TaskTunnel: 0xe316bc24} {
		if example.Kind() != kind || newTaskNumber(kind).Kind() != kind {
			t.Fatalf("wrong task kind for %s", example)
		}
	}
	id := newTaskNumber(TaskShell)
	label := id.String()
	if len(label) != 8 || TaskID(1).String() != "00000001" || taskNumber(label) != id || taskNumber(strings.Repeat("A", 8)) != 0 {
		t.Fatalf("invalid displayed task ID %q", label)
	}
	if !isTaskIDPrefix("AF") || isShortTaskID("AF") || !isShortTaskID("ABCDEF") {
		t.Fatal("selectors accept uppercase prefixes from two characters")
	}
	// JSON has numeric IDs even though user-facing text uses hexadecimal.
	const example TaskID = 0xab123456
	wire, err := json.Marshal(sessionTarget{Instance: example})
	if err != nil || string(wire) != `{"instance":2870096982}` {
		t.Fatalf("session target encoded as %s (%v)", wire, err)
	}
}

func TestTaskSelectorRejectsSameIDOnDifferentHosts(t *testing.T) {
	const id TaskID = 0xab123456
	rows := []selectedTask{
		{Ref: TaskRef{Host: "work", ID: id}},
		{Ref: TaskRef{Host: "home", ID: id}},
	}
	if _, err := matchTask(id.String(), rows); err == nil {
		t.Fatal("an unqualified ID matched across multiple hosts")
	}
}
