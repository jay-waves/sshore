package sshfront

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	xterm "golang.org/x/term"
)

func Confirm(ctx context.Context, prompt string) (bool, error) {
	if !xterm.IsTerminal(int(os.Stdin.Fd())) {
		return false, fmt.Errorf("SSH host trust requires an interactive terminal")
	}
	answer, err := readSSHLine(ctx, termui.CleanText(prompt)+" Type yes: ")
	return strings.TrimSpace(answer) == "yes", err
}

func readSSHLine(ctx context.Context, prompt string) (string, error) {
	return ReadInput(ctx, func(input *termui.Input) (string, error) { return input.Read(prompt) })
}

func ReadInput(ctx context.Context, read func(*termui.Input) (string, error)) (string, error) {
	var answer string
	err := termui.WithLocalInput(ctx, func(input *termui.Input) error {
		var err error
		answer, err = read(input)
		return err
	})
	if errors.Is(err, termui.ErrTerminalRequired) {
		return "", fmt.Errorf("SSH authentication requires an interactive terminal")
	}
	return answer, err
}

const MaxResponse = 4096

func Secret(ctx context.Context, identity string) ([]byte, error) {
	if !xterm.IsTerminal(int(os.Stdin.Fd())) || !xterm.IsTerminal(int(os.Stdout.Fd())) {
		return nil, fmt.Errorf("SSH authentication requires an interactive terminal")
	}
	prompt := termui.CleanText(identity) + ": "
	if strings.HasPrefix(identity, "\x00password:") {
		prompt = termui.CleanText(strings.TrimPrefix(identity, "\x00password:")) + "'s password: "
	}
	if strings.HasPrefix(identity, "\x00challenge:") {
		var challenge sshio.Challenge
		if err := json.Unmarshal([]byte(strings.TrimPrefix(identity, "\x00challenge:")), &challenge); err != nil {
			return nil, err
		}
		for _, line := range []string{challenge.Title, challenge.Instruction} {
			if line != "" {
				fmt.Fprintln(os.Stderr, termui.CleanText(line))
			}
		}
		prompt = termui.CleanText(challenge.Question)
		if challenge.Echo {
			answer, err := readSSHLine(ctx, prompt)
			if err != nil {
				return nil, err
			}
			if len(answer) > MaxResponse {
				return nil, fmt.Errorf("SSH response is too long")
			}
			return []byte(answer), nil
		}
	}
	return readSSHSecret(ctx, prompt)
}

// Reuse the joined console reader so cancellation cannot leave stdin owned by
// an abandoned password prompt. Secret bytes never enter readline or history.
func readSSHSecret(parent context.Context, prompt string) ([]byte, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	restore, err := term.RawConsole()
	if err != nil {
		return nil, err
	}
	defer restore()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	type input struct {
		data []byte
		err  error
	}
	incoming := make(chan input)
	stop, err := term.StartKeyboard(ctx, func(data []byte, err error) {
		select {
		case incoming <- input{data, err}:
		case <-ctx.Done():
			clear(data)
		}
	})
	if err != nil {
		return nil, err
	}
	defer func() { cancel(); stop() }()
	if _, err := fmt.Fprint(os.Stderr, termui.CleanText(prompt)); err != nil {
		return nil, err
	}
	defer fmt.Fprint(os.Stderr, "\r\n")
	secret := make([]byte, 0, MaxResponse)
	accepted := false
	defer func() {
		if !accepted {
			clear(secret)
		}
	}()
	escape := 0
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case event := <-incoming:
			for _, key := range event.data {
				if key == 3 {
					clear(event.data)
					return nil, context.Canceled
				}
				if escape > 0 {
					if escape == 1 && (key == '[' || key == 'O') {
						escape = 2
					} else if escape == 1 || key >= '@' && key <= '~' {
						escape = 0
					}
					continue
				}
				switch key {
				case '\r', '\n':
					clear(event.data)
					accepted = true
					return secret, nil
				case 4:
					clear(event.data)
					return nil, io.EOF
				case 8, 127:
					_, size := utf8.DecodeLastRune(secret)
					clear(secret[len(secret)-size:])
					secret = secret[:len(secret)-size]
				case 21:
					clear(secret)
					secret = secret[:0]
				case 27:
					escape = 1
				default:
					if len(secret) >= MaxResponse {
						clear(event.data)
						return nil, fmt.Errorf("SSH response is too long")
					}
					secret = append(secret, key)
				}
			}
			clear(event.data)
			if event.err != nil {
				return nil, event.err
			}
		}
	}
}
