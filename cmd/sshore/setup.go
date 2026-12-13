package main

import (
	"fmt"
	"io"
)

func negotiateSetup(stream io.Reader) (message, error) {
	m, err := readMessage(stream)
	if err != nil {
		return message{}, fmt.Errorf("remote setup failed: %w", err)
	}
	if m.Type == "setup_ready" {
		return m, nil
	}
	if err := peerError(m, "remote"); err != nil {
		return message{}, err
	}
	return message{}, fmt.Errorf("unexpected setup response: %s", m.Type)
}
