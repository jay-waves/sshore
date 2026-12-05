package main

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

func (s *shellTask) serveHostedTask(c net.Conn, m message) error {
	switch m.Type {
	case "route_resource":
		s.serveRoutedResource(c, m)
	case "approval_request":
		if err := s.requestApproval(c, m); err != nil {
			return writeMessage(c, message{Type: "error", SoftwareVersion: version, Error: err.Error()})
		}
	default:
		return writeMessage(c, message{Type: "fatal", Error: "unsupported hosted shell operation"})
	}
	return nil
}

func (tasks *daemonTasks) registerHostedShell(req hostedShellRequest) (*shellTask, error) {
	s, err := tasks.newShell(req.Name, req.Directory, req.Env, req.parent, true)
	if err != nil {
		if errors.Is(err, errObjectNameInUse) {
			return nil, fmt.Errorf("name %s already exists; use a different shell name", req.Name)
		}
		return nil, err
	}
	return s, nil
}

// Resolve the target against the same daemon that will accept the connection.
func resolveHostedShell(name, instance string) (shellSetup, error) {
	if err := validSession(name); err != nil {
		return shellSetup{}, err
	}
	_, record, err := accountState(time.Second)
	if err != nil {
		return shellSetup{}, err
	}
	rows, err := (taskQuery{Kind: "hosted", Ref: name, UID: taskNumber(instance)}).readLive(record)
	if err != nil || len(rows) == 0 {
		return shellSetup{}, err
	}
	row := rows[0]
	return shellSetup{
		Daemon: record.daemonEndpoint,
		Target: sessionTarget{Instance: row.Ref.ID, Name: row.Name, Hosted: true},
	}, nil
}

func registerPlatformDaemonRoutes(mux *http.ServeMux, tasks *daemonTasks) {
	mux.HandleFunc("POST /shells", func(w http.ResponseWriter, r *http.Request) {
		var req hostedShellRequest
		if !readDaemonBody(w, r, &req) {
			return
		}
		if !filepath.IsAbs(req.Directory) {
			http.Error(w, "invalid shell creation", 400)
			return
		}
		shell, err := tasks.registerHostedShell(req)
		if err != nil {
			status := http.StatusConflict
			if errors.Is(err, errDaemonDraining) {
				status = http.StatusServiceUnavailable
			}
			http.Error(w, err.Error(), status)
			return
		}
		_ = json.MarshalWrite(w, shell.sessionTarget)
	})
}
