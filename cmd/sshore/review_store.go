package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/jay-waves/sshore/internal/shellproto"
	"github.com/jay-waves/sshore/internal/tun"
)

type operation = shellproto.Operation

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
	if len(ops) != 1 {
		return fmt.Errorf("request must contain one resource operation")
	}
	op := ops[0]
	if op.Name != "" && validAlias(op.Name) != nil {
		return fmt.Errorf("invalid resource name")
	}
	switch op.Kind {
	case "mount":
		if op.Protocol != "" || op.VirtualIP != "" || op.WorkerID != "" {
			return fmt.Errorf("invalid mount operation")
		}
		if len(op.LocalHint) > 4096 || strings.ContainsAny(op.LocalHint, "\x00\r\n") {
			return fmt.Errorf("invalid local endpoint hint")
		}
		if !validOperationPath(op.Path) {
			return fmt.Errorf("invalid mount path")
		}
	case "mount-reverse":
		if op.Path != "/" || op.ReadOnly || op.LocalHint != "" || op.Protocol != "" || op.VirtualIP != "" || op.WorkerID != "" {
			return fmt.Errorf("invalid reverse mount operation")
		}
	case "tunnel":
		if op.Path != "" || op.LocalHint != "" || op.ReadOnly || op.Protocol != "tcp" && op.Protocol != "udp" || op.VirtualIP != tun.ReverseAddress || !validRequestID(op.WorkerID) {
			return fmt.Errorf("invalid reverse network operation")
		}
	default:
		return fmt.Errorf("unsupported resource operation")
	}
	return nil
}

// IPC paths are slash-prefixed on both host platforms.
func validOperationPath(path string) bool {
	return strings.HasPrefix(path, "/") && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\r\n")
}

func validRequestID(id string) bool { return validOpaqueUID(id) }
