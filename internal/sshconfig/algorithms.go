package sshconfig

import (
	"fmt"

	"strings"
)

// CheckAlgorithm rejects SSH configuration that excludes the required algorithm.
func CheckAlgorithm(required, spec string) error {
	if spec == "" {
		return nil
	}
	mode := spec[0]
	if mode == '-' || mode == '+' || mode == '^' {
		spec = spec[1:]
	}
	patterns := strings.Split(spec, ",")
	for _, pattern := range patterns {
		if pattern == "" || strings.ContainsAny(pattern, " \t\r\n") {
			return fmt.Errorf("invalid SSH algorithm list")
		}
	}
	if mode == '+' || mode == '^' {
		return nil
	}
	if matchPatterns(patterns, required) == (mode == '-') {
		return fmt.Errorf("configuration excludes required algorithm %s", required)
	}
	return nil
}
