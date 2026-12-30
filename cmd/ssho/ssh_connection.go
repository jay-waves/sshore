package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshfront"
	"github.com/jay-waves/sshore/internal/termui"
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

const maxSSHPrompt = 8192
const maxSSHResponse = sshfront.MaxResponse

func confirmSSHHost(ctx context.Context, prompt string) (bool, error) {
	return sshfront.Confirm(ctx, prompt)
}
func promptSSHSecret(ctx context.Context, identity string) ([]byte, error) {
	return sshfront.Secret(ctx, identity)
}
func readSSHInput(ctx context.Context, read func(*termui.Input) (string, error)) (string, error) {
	return sshfront.ReadInput(ctx, read)
}

func registeredWSL(host string) bool { return sshfront.RegisteredWSL(host) }

func openAccountChannel(ctx context.Context, opts sshio.Options, diagnostic io.Writer) (*sshio.Process, error) {
	client, err := dialAccount(ctx, opts, diagnostic)
	if err != nil {
		return nil, err
	}
	return sshio.StartConnected(ctx, client, opts, diagnostic)
}

func dialAccount(ctx context.Context, opts sshio.Options, diagnostic io.Writer) (*sshio.Client, error) {
	client, err := sshfront.Dial(ctx, opts, "ssho", diagnostic)
	if errors.Is(err, sshfront.ErrWSL) {
		return nil, fmt.Errorf("%w: %w", errDialUnavailable, err)
	}
	return client, err
}
