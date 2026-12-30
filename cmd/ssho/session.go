package main

import "time"

// Shell is the session state shared by the daemon, clients and history.
// SeenAt is zero for live shells. Route is learned by the observing client.
type Shell struct {
	MachineID                          string
	Instance, Stack                    TaskID      `json:",omitzero"`
	Position                           int         `json:",omitzero"`
	Host                               string      `json:",omitzero"`
	HostInfo                           HostInfo    `json:",omitzero"`
	SourceHost                         string      `json:",omitzero"`
	Name, State                        string      `json:",omitzero"`
	PID                                int         `json:",omitzero"`
	Directory, ProgramLine, Foreground string      `json:",omitzero"`
	Hosted, Screen, Pinned             bool        `json:",omitzero"`
	PinUntil, DetachedAt               time.Time   `json:",omitzero"`
	SeenAt                             time.Time   `json:",omitzero"`
	Route                              *Connection `json:",omitempty"`
}

func retentionDetail(screen bool, until time.Time) string {
	if screen {
		return "persistent screen"
	}
	if until.IsZero() {
		return "kept until next attach"
	}
	return "kept until next attach or " + until.Local().Format(time.RFC3339)
}
