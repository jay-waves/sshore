package termui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/shell"
)

func openLFFile(ctx context.Context, key rune, name string) error {
	if key == 'o' {
		return openLFPath(ctx, name)
	}
	variable := "PAGER"
	if key == 'e' {
		variable = "EDITOR"
	}
	if err := checkLFText(name); err != nil {
		if errors.Is(err, errLFNonText) {
			return fmt.Errorf("%w; use o to open with the system", err)
		}
		return err
	}
	value := strings.TrimSpace(os.Getenv(variable))
	if value == "" {
		return fmt.Errorf("%s is not set", variable)
	}
	argv, err := shell.ParseCommand(value)
	if err != nil || len(argv) == 0 || argv[0] == "" {
		return fmt.Errorf("invalid %s command", variable)
	}
	cmd := exec.CommandContext(ctx, argv[0], append(argv[1:], name)...)
	if cmd.Err != nil {
		return fmt.Errorf("%s: %w", variable, cmd.Err)
	}
	cmd.Dir = filepath.Dir(name)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
