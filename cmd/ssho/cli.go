package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/wsl"
	xterm "golang.org/x/term"
)

func run(args []string) (int, error) {
	commandDebug = false
	if len(args) >= 2 && args[0] == "daemon" && args[1] == "plain-shell-worker" {
		return runPlainShellWorker(args[2:])
	}
	if len(args) == 0 {
		return 0, showHelp("", os.Stdout)
	}
	if len(args) > 1 && (args[0] == "-v" || args[0] == "--verbose") {
		args = append([]string{args[1], args[0]}, args[2:]...)
	}
	command, args := canonicalCommand(args[0]), args[1:]
	switch command {
	case "--help":
		return 0, showHelp("", os.Stdout)
	case "-V", "--version":
		if len(args) != 0 {
			return 2, usage("--version takes no arguments")
		}
		fmt.Println("ssho", version)
		return 0, nil
	case "dial":
		return commandResult(runDial(args))
	}

	spec, ok := cliCommands[command]
	if !ok {
		return 2, usage("unknown command: %s", command)
	}
	parsed, err := spec.parse(args, command)
	if errors.Is(err, errHelp) {
		return 0, showHelp(command, os.Stdout)
	}
	if err != nil {
		return 2, err
	}
	commandDebug = parsed.has("-v")
	if commandDebug && spec.ssh && parsed.command != "tunnel" && len(parsed.operands) != 0 {
		target := parsed.operand(0)
		if parsed.command == "mount" && len(parsed.operands) == 2 && parsed.operand(1) != "local" {
			target = parsed.operand(1)
		} else if parsed.command == "lsof" {
			target, _ = splitHostProtocol(target)
		} else if parsed.command == "mount" && strings.Contains(target, ":") {
			target, _, _ = splitMountEndpoint(target)
		}
		if target != "" && !registeredWSL(target) {
			parsed.ssh = append([]string{"-v"}, parsed.ssh...)
		}
	}
	debugf("command started: %s", parsed.command)
	return auditCommand(parsed, func() (int, error) { return spec.run(parsed) })
}

type usageError struct{ message string }

func (e *usageError) Error() string          { return e.message }
func usage(format string, args ...any) error { return &usageError{fmt.Sprintf(format, args...)} }

var errHelp = errors.New("help requested")

func runDaemonCommand(cliArguments) (int, error) {
	return 0, runDaemon()
}

func runDetach(parsed cliArguments) (int, error) {
	id := shellIDFromEnvironment()
	if id == 0 {
		return 0, fmt.Errorf("run this command inside an ssho shell")
	}
	daemon, err := existingDaemon()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	return 0, callDaemon(ctx, daemon.DaemonEndpoint, "Shell.Detach", pinRequest{id, parsed.ttl}, &struct{}{})
}

func runShell(parsed cliArguments) (int, error) {
	debugf("preparing shell: command=%s scope=%d host=%s", parsed.command, parsed.task.scope, parsed.task.host)
	if runtime.GOOS == "windows" && parsed.task.scope == taskSSH {
		registered, _ := wsl.IsRegistered(parsed.task.host)
		if registered {
			if len(parsed.ssh) != 0 {
				return 2, usage("WSL distributions do not accept SSH options")
			}
			parsed.wslDistribution = parsed.task.host
		}
	}
	if runtime.GOOS == "windows" && parsed.task.scope == taskMount {
		if distro, guestPath, ok := wsl.ParseUNC(parsed.startupDirectory); ok {
			registered, _ := wsl.IsRegistered(distro)
			if registered {
				parsed.task.scope, parsed.task.host = taskSSH, distro
				parsed.startupDirectory = guestPath
				parsed.wslDistribution = distro
			}
		}
	}
	o, err := newShellRequest(parsed)
	if err != nil {
		return 2, err
	}
	stdinTTY := xterm.IsTerminal(int(os.Stdin.Fd()))
	wantPTY := o.start.pin || len(o.start.argv) == 0
	switch parsed.terminalMode {
	case "-t":
		wantPTY = stdinTTY
		if !wantPTY {
			if o.noEscape || o.start.noLogin || o.start.noProfile {
				return 2, usage("terminal options require a PTY; use -tt with redirected input")
			}
			fmt.Fprintln(os.Stderr, "Pseudo-terminal will not be allocated because stdin is not a terminal.")
		}
	case "-tt":
		wantPTY = true
	case "-T":
		wantPTY = false
	}
	if o.start.pin && !wantPTY {
		return 2, usage("screen requires a PTY; use -tt with redirected input")
	}
	o.redirectedPTY = wantPTY && parsed.terminalMode != "" && (!stdinTTY || !xterm.IsTerminal(int(os.Stdout.Fd())))
	if parsed.task.scope == taskMount {
		if err := applyMountLaunch(&o); err != nil {
			return 1, err
		}
	}
	if !wantPTY {
		if parsed.has("--breakaway") && o.route.wslDistribution == "" {
			return runBreakaway(o.start.directory, o.start.argv)
		}
		code, err := runShellCommand(o)
		if err == nil && code == 0 {
			auditAction("shell_command_completed", parsed.command)
		}
		return code, err
	}
	return executeShellCommand(o)
}

func runKill(parsed cliArguments) (int, error) {
	if parsed.has("--all") {
		route, err := resolveAccountRoute(parsed, selectedTask{})
		if err != nil {
			return 2, err
		}
		return runKillAll(route, parsed.has("--reset"))
	}
	return runTaskStops(parsed)
}

func runAttach(parsed cliArguments) (int, error) {
	target, err := selectCLITask(parsed)
	if err != nil {
		return 2, err
	}
	if parsed.task.scope == taskSSH {
		records, err := recentConnections()
		if err != nil {
			return 1, err
		}
		for i := range records {
			if records[i].Host == parsed.task.host {
				target.Connection = &records[i]
				break
			}
		}
	}
	route, err := resolveAccountRoute(parsed, target)
	if err != nil {
		return 2, err
	}
	return executeShellCommand(shellRequest{
		route: route, instance: target.Ref.ID, hosted: target.Hosted,
		noEscape: parsed.has("--no-escape"), auditCommand: parsed.command,
	})
}

type exitStatusError interface {
	error
	ExitStatus() int
}

type shellStart struct {
	directory               string
	argv                    []string
	pin, noLogin, noProfile bool
}

type shellRequest struct {
	route                           accountRoute
	instance                        TaskID
	hosted, noEscape, redirectedPTY bool
	start                           *shellStart // nil attaches to an existing shell
	auditCommand                    string
}

func newShellRequest(parsed cliArguments) (shellRequest, error) {
	route, err := resolveAccountRoute(parsed, selectedTask{})
	if err != nil {
		return shellRequest{}, err
	}
	return shellRequest{
		route: route, noEscape: parsed.has("--no-escape"), auditCommand: parsed.command,
		start: &shellStart{
			directory: parsed.startupDirectory, argv: parsed.argv, pin: parsed.command == "screen",
			noLogin: parsed.has("--no-login"), noProfile: parsed.has("--no-profile"),
		},
	}, nil
}

func executeShellCommand(o shellRequest) (int, error) {
	if !o.route.local {
		return runClient(o)
	}
	// A local command console can outlive its last attached session.
	stop, err := leaseActivity(leaseRequest{})
	if err != nil {
		return 1, err
	}
	defer stop()
	if o.start == nil && o.instance == 0 {
		if err := resolveDetachedAttach(&o, shellIDFromEnvironment(), ""); err != nil {
			return 1, err
		}
	}
	if handled, err := handoffShell(o); handled {
		if err != nil {
			return 1, err
		}
		auditAction("shell_handoff_accepted", o.auditCommand)
		return 0, nil
	}
	return runClient(o)
}

const localEndpointPrefix = ":"
const originEndpointPrefix = "::"

func formatCLIEndpoint(host, value string) string {
	switch host {
	case "":
		// A leading colon in a local relative path must survive formatting.
		if strings.HasPrefix(value, ":") {
			value = "./" + value
		}
		return localEndpointPrefix + value
	case originHostKey:
		return originEndpointPrefix + value
	default:
		return sshio.FormatEndpoint(host, value)
	}
}

func splitEndpoint(value string) (host, suffix string, err error) {
	switch {
	case strings.HasPrefix(value, originEndpointPrefix):
		return originHostKey, value[len(originEndpointPrefix):], nil
	case strings.HasPrefix(value, localEndpointPrefix):
		return "", value[len(localEndpointPrefix):], nil
	}
	address, offset := value, 0
	if user, after, ok := strings.Cut(value, "@"); ok && !strings.ContainsAny(user, ":/\\") {
		address, offset = after, len(user)+1
	}
	start := 0
	if strings.HasPrefix(address, "[") {
		end := strings.IndexByte(address, ']')
		if end < 0 || end+1 == len(address) || address[end+1] != ':' {
			return "", "", usage("use [HOST]:VALUE for an IPv6 endpoint")
		}
		start = end + 1
	} else if ip := net.ParseIP(address); ip != nil && strings.Contains(address, ":") {
		return "", "", usage("IPv6 endpoints require brackets")
	}
	separator := strings.IndexByte(address[start:], ':')
	if separator < 0 {
		return "", "", usage("endpoint requires a colon: use HOST:VALUE, :VALUE or ::VALUE")
	}
	separator += offset + start
	host = value[:separator]
	if strings.ContainsAny(host, "/\\") || host == "." || host == ".." {
		return "", "", usage("invalid endpoint host")
	}
	host, err = endpointHost(host)
	return host, value[separator+1:], err
}

// Endpoint syntax requires brackets around IPv6; OpenSSH receives the bare address.
func endpointHost(host string) (string, error) {
	if err := validSSHDestination(host); err != nil {
		return "", err
	}
	user, address := "", host
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		user, address = host[:i+1], host[i+1:]
	}
	if strings.ContainsAny(address, "[]") {
		if len(address) < 2 || address[0] != '[' || address[len(address)-1] != ']' || net.ParseIP(address[1:len(address)-1]) == nil {
			return "", usage("invalid bracketed SSH destination")
		}
		address = address[1 : len(address)-1]
	} else if strings.Contains(address, ":") {
		return "", usage("IPv6 endpoints require brackets")
	}
	if address == "" {
		return "", usage("invalid SSH destination")
	}
	return user + address, nil
}

// validSSHDestination applies to SSH aliases as well as user@host addresses.
func validSSHDestination(host string) error {
	if host == "" || strings.HasPrefix(host, "-") || strings.IndexFunc(host, func(r rune) bool { return r <= 32 || r == 127 }) >= 0 {
		return usage("invalid SSH destination")
	}
	return nil
}

func cleanText(s string) string { return termui.CleanText(s) }
