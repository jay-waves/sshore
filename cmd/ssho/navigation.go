package main

import (
	"context"
	"fmt"

	"strings"
	"time"
	"unicode"

	"github.com/jay-waves/sshore/internal/sshfront"
	"github.com/jay-waves/sshore/internal/termui"
)

func chooseHost() error {
	host, err := sshfront.ReadInput(context.Background(), func(input *termui.Input) (string, error) { return input.Read("SSH host: ") })
	host = strings.TrimSpace(host)
	if err != nil || host == "" {
		return err
	}
	return (destination{Host: host, Op: "attach"}).open(true)
}

// The child owns the keyboard. Keep the caller's SSH connection alive,
// and defer transport recovery until the child releases the terminal.
func whileAway(open func() error, pulse <-chan time.Time, send func(frame) error, incoming <-chan frame, failed <-chan error, notice *string) error {
	done := make(chan error, 1)
	go func() { done <- open() }()
	var lost error
	for {
		select {
		case err := <-done:
			if err != nil {
				*notice = termui.CleanText(err.Error())
			}
			return lost
		case err := <-failed:
			lost = err
			pulse = nil
		case <-pulse:
			if err := send(frame{Op: "pulse", Remote: true}); err != nil {
				lost = err
				pulse = nil
			}
		case f := <-incoming:
			if f.Op == "shutdown" {
				lost = fmt.Errorf("calling daemon stopped")
				pulse = nil
			}
		}
	}
}

// A guest may suggest a host, never a local SSH option, executable or file.
// Ask on the owning console after stopping the guest keyboard reader.
func (d destination) follow(fromGuest bool) error {
	if fromGuest {
		if d.Host == "" || strings.HasPrefix(d.Host, "-") || strings.IndexFunc(d.Host, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }) >= 0 ||
			d.Directory != "" || len(d.Args) != 0 || d.Expected != nil || (d.Op != "shell" && d.Op != "screen" && d.Op != "attach") {
			return fmt.Errorf("invalid guest navigation request")
		}
		target := d.Op
		if d.ID != 0 {
			target = fmt.Sprintf("attach shell/%08x", d.ID)
		}
		prompt := fmt.Sprintf("Guest requests %s on %q via this computer. Type yes: ", target, d.Host)
		answer, err := sshfront.ReadInput(context.Background(), func(input *termui.Input) (string, error) { return input.Read(prompt) })
		if err != nil || strings.TrimSpace(answer) != "yes" {
			return err
		}
	}
	return d.open(true)
}
