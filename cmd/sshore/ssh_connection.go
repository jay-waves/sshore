package main

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/lesismal/arpc"
	xterm "golang.org/x/term"
)

func sshConnectionOptions(o options) sshio.Options {
	return sshio.Options{Host: o.host, Args: o.ssh, Environment: o.environment, Directory: o.sshDirectory,
		ExpectedDestination: o.mountDestination, Confirm: confirmSSHHost, Secret: promptSSHSecret}
}

func withSSHDiagnostics(o sshio.Options, out io.Writer, auth *sshAuthEndpoint) sshio.Options {
	o.IgnoredForwarding = func(ctx context.Context, host string) {
		warning := ignoredSSHForwarding(host)
		if !auth.report(ctx, "/warn", warning) {
			logSSHWarning(out, warning)
		}
	}
	o.Diagnostic = func(ctx context.Context, detail string) {
		if !auth.report(ctx, "/diagnostic", detail) {
			logSSHDiagnostic(out, detail)
		}
	}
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
	return readSSHInput(ctx, func(input *termui.Input) (string, error) { return input.Read(prompt, false) })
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

// Bound loopback connection setup and idle retention. Prompt input stays
// cancellable without imposing a fixed deadline on the user's decision.
type sshAuthEndpoint struct {
	Address string
	Token   string
}

func callSSHAuth[Reply any](ctx context.Context, auth *sshAuthEndpoint, method, prompt string, reply *Reply) error {
	endpoint := daemonEndpoint{ControlAddress: auth.Address, Token: auth.Token}
	return callDaemon(ctx, endpoint, method, prompt, reply)
}

func (auth *sshAuthEndpoint) report(ctx context.Context, route, detail string) bool {
	if auth == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var ack struct{}
	return callSSHAuth(ctx, auth, route, detail, &ack) == nil
}

func (auth *sshAuthEndpoint) callbacks() (confirm func(context.Context, string) (bool, error), secret func(context.Context, string) ([]byte, error)) {
	if auth == nil {
		return nil, nil
	}
	confirm = func(ctx context.Context, prompt string) (bool, error) {
		var answer bool
		err := callSSHAuth(ctx, auth, "/ask", prompt, &answer)
		return answer, err
	}
	secret = func(ctx context.Context, prompt string) ([]byte, error) {
		var answer []byte
		if err := callSSHAuth(ctx, auth, "/unlock", prompt, &answer); err != nil {
			clear(answer)
			return nil, err
		}
		if len(answer) > maxSSHResponse {
			clear(answer)
			return nil, fmt.Errorf("invalid SSH authentication response")
		}
		return answer, nil
	}
	return confirm, secret
}

func startSSHAuthBroker() (*sshAuthEndpoint, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	token := resourceToken()
	record := daemonRecord{daemonEndpoint: daemonEndpoint{Token: token, Version: version}}
	prompts := make(chan struct{}, 1)
	broker := arpc.NewServer()
	broker.MaxLoad = 64
	// JSON escaping can expand each prompt byte to six bytes.
	broker.Handler.SetMaxBodyLen(6*maxSSHPrompt + 1024)
	type connectionKey struct{}
	type lifetime struct {
		ctx    context.Context
		cancel context.CancelFunc
	}
	// The server starts reading before invoking its connected callback.
	var connections sync.Mutex
	promptContext := func(client *arpc.Client) context.Context {
		connections.Lock()
		defer connections.Unlock()
		if value, ok := client.Get(connectionKey{}); ok {
			return value.(lifetime).ctx
		}
		connCtx, stop := context.WithCancel(ctx)
		client.Set(connectionKey{}, lifetime{connCtx, stop})
		return connCtx
	}
	broker.Handler.HandleDisconnected(func(client *arpc.Client) {
		connections.Lock()
		defer connections.Unlock()
		if value, ok := client.Get(connectionKey{}); ok {
			value.(lifetime).cancel()
			return
		}
		connCtx, stop := context.WithCancel(ctx)
		stop()
		client.Set(connectionKey{}, lifetime{connCtx, stop})
	})

	for _, method := range []string{"/warn", "/diagnostic", "/ask", "/unlock"} {
		// Keep the reader free to detect disconnects while a prompt is active.
		broker.Handler.Handle(method, func(call *arpc.Context) {
			var request daemonRPCRequest[string]
			if err := call.Bind(&request); err != nil || len(request.Body) > maxSSHPrompt {
				_ = call.Error("invalid SSH broker request")
				return
			}
			if !authorizeDaemonRPC(call, request.Token, request.Version, record) {
				return
			}
			switch method {
			case "/warn":
				logSSHWarning(os.Stderr, request.Body)
			case "/diagnostic":
				logSSHDiagnostic(os.Stderr, request.Body)
			default:
				promptCtx := promptContext(call.Client)
				select {
				case prompts <- struct{}{}:
					defer func() { <-prompts }()
				case <-promptCtx.Done():
					return
				}
				if promptCtx.Err() != nil {
					return
				}
				if method == "/ask" {
					answer, err := confirmSSHHost(promptCtx, request.Body)
					if err != nil {
						_ = call.Error("terminal input failed")
						return
					}
					_ = call.Write(answer)
					return
				}
				answer, err := promptSSHSecret(promptCtx, request.Body)
				defer clear(answer)
				if err != nil {
					_ = call.Error("terminal input failed")
					return
				}
				_ = call.Write(answer)
				return
			}
			_ = call.Write(struct{}{})
		}, method == "/ask" || method == "/unlock")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = broker.Serve(listener)
		cancel()
	}()
	return &sshAuthEndpoint{Address: listener.Addr().String(), Token: token}, sync.OnceFunc(func() {
		cancel()
		_ = listener.Close()
		<-done
		// Join the active prompt so shutdown includes terminal restoration.
		prompts <- struct{}{}
	}), nil
}
