package main

import (
	"context"
	"fmt"
	"strings"
)

type operation struct {
	Kind      string `json:"kind"`
	ReadOnly  bool   `json:"read_only,omitempty"`
	Path      string `json:"path,omitempty"`
	LocalHint string `json:"local_hint,omitempty"`
}

type requestRecord struct {
	scope      context.Context
	succeeded  bool
	transport  *clientTransport
	Connection recentConnection
	PID        int
	ID         string
	Directory  string
	Operations []operation
}

func requestMountApproval(op operation) (int, error) {
	m, err := requestApprovalResult(context.Background(), op)
	if err != nil {
		return 1, err
	}
	return m.Code, nil
}

func validateOperations(ops []operation) error {
	if len(ops) != 1 || ops[0].Kind != "mount" {
		return fmt.Errorf("request must contain one mount operation")
	}
	op := ops[0]
	if len(op.LocalHint) > 4096 || strings.ContainsAny(op.LocalHint, "\x00\r\n") {
		return fmt.Errorf("invalid local endpoint hint")
	}
	if !validOperationPath(op.Path) {
		return fmt.Errorf("invalid mount path")
	}
	return nil
}

// Paths are slash-prefixed on the wire on both host platforms.
func validOperationPath(path string) bool {
	return strings.HasPrefix(path, "/") && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\r\n")
}

func validRequestID(id string) bool { return validOpaqueUID(id) }
