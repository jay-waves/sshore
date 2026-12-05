package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/ports"
)

const maxRequestItems = 16

const listFiles = "lf"

type operation struct {
	Kind      string     `json:"kind"`
	Checksum  bool       `json:"checksum,omitempty"`
	Recursive bool       `json:"recursive,omitempty"`
	ReadOnly  bool       `json:"read_only,omitempty"`
	Path      string     `json:"path,omitempty"`
	Name      string     `json:"name,omitempty"`
	Size      int64      `json:"size,omitempty"`
	Forward   ports.Rule `json:"forward,omitzero"`
	LocalHint string     `json:"local_hint,omitempty"`
}

type requestRecord struct {
	scope       context.Context
	succeeded   bool
	selectedDir string
	transport   *clientTransport
	Connection  recentConnection
	PID         int
	ID          string
	Directory   string
	Operations  []operation
}

func requestOperations(ops []operation) (int, error) {
	m, err := requestApprovalResult(context.Background(), ops)
	if err != nil {
		return 1, err
	}
	return m.Code, nil
}

func validateOperations(ops []operation) error {
	if len(ops) == 0 || len(ops) > maxRequestItems {
		return fmt.Errorf("request must contain 1–%d operations", maxRequestItems)
	}
	var total int64
	first := ops[0]
	var forwardPorts map[int]bool
	if first.Kind == "forward" && len(ops) > 1 {
		forwardPorts = make(map[int]bool, len(ops))
	}
	for _, op := range ops {
		if (op.Kind == "forward") != (first.Kind == "forward") {
			return fmt.Errorf("forward requests cannot be mixed with other operations")
		}
		if len(op.LocalHint) > 4096 || strings.ContainsAny(op.LocalHint, "\x00\r\n") {
			return fmt.Errorf("invalid local endpoint hint")
		}

		if op.ReadOnly && op.Kind != "mount" {
			return fmt.Errorf("unexpected read-only flag")
		}
		if op.Checksum && !op.Recursive {
			return fmt.Errorf("checksum requires recursive copy")
		}
		if op.Recursive && (op.Kind != "download" && op.Kind != "upload" || op.Size != 0) {
			return fmt.Errorf("invalid recursive copy request")
		}
		switch op.Kind {
		case listFiles:
			if len(ops) != 1 || !validOpaqueUID(op.Name) || op != (operation{Kind: listFiles, Name: op.Name}) {
				return fmt.Errorf("invalid file browser request")
			}
		case "download", "upload", "mount":
			if !validOperationPath(op.Path) {
				return fmt.Errorf("invalid remote path")
			}
			if op.Forward != (ports.Rule{}) {
				return fmt.Errorf("unexpected port in file request")
			}
			if op.Kind == "mount" && len(ops) != 1 {
				return fmt.Errorf("mount requests cannot be batched")
			}
			if op.Kind == "download" {
				if err := files.ValidateName(op.Name); err != nil {
					return err
				}
				if op.Size < 0 || op.Size > (1<<63-1)-total {
					return fmt.Errorf("invalid download size")
				}
				total += op.Size
			} else if op.Name != "" || op.Size != 0 {
				return fmt.Errorf("unexpected upload metadata")
			}
		case "forward":
			if err := validateForwardProposal(op); err != nil {
				return err
			}
			rule := op.Forward
			if forwardPorts != nil {
				if rule.LocalPort != rule.RemotePort || rule.Reverse != first.Forward.Reverse ||
					rule.UDP != first.Forward.UDP || forwardPorts[rule.RemotePort] {
					return fmt.Errorf("invalid batch of mirrored forwards")
				}
				forwardPorts[rule.RemotePort] = true
			}
		default:
			return fmt.Errorf("unsupported requested operation")
		}
	}
	return nil
}

// Paths are slash-prefixed on the wire on both host platforms.
func validOperationPath(path string) bool {
	return strings.HasPrefix(path, "/") && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\r\n")
}

func validRequestID(id string) bool { return validOpaqueUID(id) }
