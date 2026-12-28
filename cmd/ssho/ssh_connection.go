package main

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/wsl"
	xterm "golang.org/x/term"
)

type accountRoute struct {
	host, sshDirectory string
	ssh                []string
	local              bool
	wslDistribution    string
	mountDestination   *sshio.Destination
}

func resolveAccountRoute(parsed cliArguments, target selectedTask) (accountRoute, error) {
	r := accountRoute{host: parsed.task.host, ssh: parsed.ssh, wslDistribution: parsed.wslDistribution}
	saved := target.Connection
	switch {
	case saved != nil:
		r.host = saved.Host
	case target.RemoteHost != "":
		r.host = target.RemoteHost
	case target.Ref.ID != 0 || parsed.task.scope != taskSSH && parsed.task.scope != taskMount:
		if len(r.ssh) != 0 {
			return r, usage("local shells do not accept SSH options")
		}
		r.host, r.local = "local", true
		return r, nil
	case parsed.task.scope == taskMount:
		return r, nil // Resolved by applyMountLaunch after terminal selection.
	}
	if saved != nil {
		args := saved.SSH
		if len(sshio.DiagnosticOptions(r.ssh)) != 0 {
			args = sshio.WithoutDiagnostics(args)
		}
		switch n := len(sshio.RouteArgs(r.ssh)); {
		case parsed.has("-p") && n == 2:
			r.ssh, r.sshDirectory = sshio.AppendWithoutPort(r.ssh, args), saved.Directory
		case n == 0:
			r.ssh, r.sshDirectory = append(r.ssh, args...), saved.Directory
		}
	}
	return r, validSSHDestination(r.host)
}

func sshConnectionOptions(o accountRoute) sshio.Options {
	return sshio.Options{Host: o.host, Args: o.ssh, Directory: o.sshDirectory,
		ExpectedDestination: o.mountDestination, Confirm: confirmSSHHost, Secret: promptSSHSecret}
}

func withSSHDiagnostics(o sshio.Options, out io.Writer) sshio.Options {
	o.IgnoredForwarding = func(ctx context.Context, host string) {
		warning := ignoredSSHForwarding(host)
		logSSHWarning(out, warning)
	}
	o.Diagnostic = func(_ context.Context, detail string) { logSSHDiagnostic(out, detail) }
	return o
}

func logSSHDiagnostic(out io.Writer, detail string) {
	fmt.Fprintf(out, "[ssho] %s\n", cleanText(detail))
}

func ignoredSSHForwarding(host string) string {
	return fmt.Sprintf("Ignoring SSH forwarding rules for %q. Use ssho forward for TCP forwarding.", host)
}

func logSSHWarning(out io.Writer, warning string) {
	warning = cleanText(warning)
	if file, ok := out.(*os.File); ok {
		logutil.New(file).Warn(fmt.Sprintf("WARNING: %s", warning))
		return
	}
	fmt.Fprintf(out, "[ssho] WARNING: %s\n", warning)
}

func confirmSSHHost(ctx context.Context, prompt string) (bool, error) {
	if !xterm.IsTerminal(int(os.Stdin.Fd())) {
		return false, fmt.Errorf("SSH host trust requires an interactive terminal")
	}
	answer, err := readSSHLine(ctx, cleanText(prompt)+" Type yes: ")
	return strings.TrimSpace(answer) == "yes", err
}

func readSSHLine(ctx context.Context, prompt string) (string, error) {
	return readSSHInput(ctx, func(input *termui.Input) (string, error) { return input.Read(prompt) })
}

func readSSHInput(ctx context.Context, read func(*termui.Input) (string, error)) (string, error) {
	var answer string
	err := termui.WithLocalInput(ctx, func(input *termui.Input) error {
		var err error
		answer, err = read(input)
		return err
	})
	if errors.Is(err, termui.ErrTerminalRequired) {
		return "", usage("SSH authentication requires an interactive terminal")
	}
	return answer, err
}

const maxSSHPrompt = 8192
const maxSSHResponse = 4096

func promptSSHSecret(ctx context.Context, identity string) ([]byte, error) {
	if !xterm.IsTerminal(int(os.Stdin.Fd())) || !xterm.IsTerminal(int(os.Stdout.Fd())) {
		return nil, fmt.Errorf("SSH authentication requires an interactive terminal")
	}
	prompt := cleanText(identity) + ": "
	if strings.HasPrefix(identity, "\x00password:") {
		prompt = cleanText(strings.TrimPrefix(identity, "\x00password:")) + "'s password: "
	}
	if strings.HasPrefix(identity, "\x00challenge:") {
		var challenge sshio.Challenge
		if err := json.Unmarshal([]byte(strings.TrimPrefix(identity, "\x00challenge:")), &challenge); err != nil {
			return nil, err
		}
		for _, line := range []string{challenge.Title, challenge.Instruction} {
			if line != "" {
				fmt.Fprintln(os.Stderr, cleanText(line))
			}
		}
		prompt = cleanText(challenge.Question)
		if challenge.Echo {
			answer, err := readSSHLine(ctx, prompt)
			if err != nil {
				return nil, err
			}
			if len(answer) > maxSSHResponse {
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
	if _, err := fmt.Fprint(os.Stderr, cleanText(prompt)); err != nil {
		return nil, err
	}
	defer fmt.Fprint(os.Stderr, "\r\n")
	secret := make([]byte, 0, maxSSHResponse)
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
					if len(secret) >= maxSSHResponse {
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

func registeredWSL(host string) bool {
	if host == "" {
		return false
	}
	ok, _ := wsl.IsRegistered(host)
	return ok
}

func openAccountChannel(ctx context.Context, opts sshio.Options, diagnostic io.Writer) (*sshio.Process, error) {
	client, err := dialAccount(ctx, opts, diagnostic)
	if err != nil {
		return nil, err
	}
	return sshio.StartConnected(ctx, client, opts, diagnostic)
}

func dialAccount(ctx context.Context, opts sshio.Options, diagnostic io.Writer) (*sshio.Client, error) {
	if !registeredWSL(opts.Host) {
		return sshio.Dial(ctx, opts)
	}
	if len(opts.Args) != 0 {
		return nil, usage("WSL distributions do not accept SSH options")
	}
	startup, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	client, err := sshio.DialWSL(startup, opts.Host, "ssho", diagnostic)
	if err != nil {
		return nil, fmt.Errorf("%w: WSL SSH: %w", errDialUnavailable, err)
	}
	return client, nil
}
