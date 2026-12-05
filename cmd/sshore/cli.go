package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/ports"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
	xterm "golang.org/x/term"
)

func run(args []string) (int, error) {
	if len(args) == 0 {
		return 0, showHelp(nil, os.Stdout)
	}
	if len(args) > 1 && args[0] == "-v" {
		args = append([]string{args[1], args[0]}, args[2:]...)
	}
	command, args := canonicalCommand(args[0]), args[1:]
	switch command {
	case "--tldr":
		if len(args) != 0 {
			return 2, usage("usage: sshore --tldr or sshore COMMAND --tldr")
		}
		return 0, showTLDR("", os.Stdout)
	case "help":
		return 0, showHelp(args, os.Stdout)
	case "-h", "--help":
		return 0, showHelp(nil, os.Stdout)
	case "-V", "--version":
		if len(args) != 0 {
			return 2, usage("--version takes no arguments")
		}
		fmt.Println("sshore", version)
		return 0, nil
	case remoteServiceCommand:
		return programResult(runRemoteService(args))
	}

	spec, ok := cliCommands[command]
	if !ok {
		return 2, usage("unknown command: %s", command)
	}
	if len(args) == 1 && args[0] == "--tldr" && spec.help != "" {
		return 0, showTLDR(command, os.Stdout)
	}
	parsed, err := spec.parse(args, command)
	if errors.Is(err, errHelp) {
		return 0, showHelp([]string{command}, os.Stdout)
	}
	if err != nil {
		return 2, err
	}
	return auditCommand(parsed, func() (int, error) { return spec.run(parsed) })
}

type usageError struct{ message string }

func (e *usageError) Error() string          { return e.message }
func usage(format string, args ...any) error { return &usageError{fmt.Sprintf(format, args...)} }

var errHelp = errors.New("help requested")

func runDaemonCommand(parsed cliArguments) (int, error) {
	switch parsed.operand(0) {
	case "":
		return 0, runDaemon()
	case "mount", "forward":
		return runResourceWorkerCommand(parsed.operand(0))
	default:
		return 2, usage("usage: sshore daemon [mount|forward]")
	}
}

func detachMessage(parsed cliArguments) (message, error) {
	m := message{Type: "detach"}
	if v := parsed.operand(0); v != "" {
		ttl, parseErr := time.ParseDuration(v)
		if parseErr != nil || ttl <= 0 {
			return m, usage("invalid duration %q; use a positive duration such as 30s, 60m or 2h", v)
		}
		m.TTLNanos = ttl.Nanoseconds()
	}
	return m, nil
}

func runDetach(parsed cliArguments) (int, error) {
	m, err := detachMessage(parsed)
	if err != nil {
		return 2, err
	}
	if current := currentShell(); current.Ref.ID != 0 && !current.Hosted {
		return 0, retentionLocalShell(current.Ref.ID, m)
	}
	return 0, retentionHostedShell(m)
}

func runShell(parsed cliArguments) (int, error) {
	o, err := shellOptions(parsed, selectedTask{})
	if err != nil {
		return 2, err
	}
	var wantPTY bool
	if len(o.argv) != 0 {
		stdinTTY := xterm.IsTerminal(int(os.Stdin.Fd()))
		wantPTY = parsed.terminalMode == "-tt" || parsed.terminalMode == "-t" && stdinTTY
		if !wantPTY && (o.pin || o.session != "" || o.noEscape) {
			return 2, usage("terminal options require a PTY; use -tt with redirected input")
		}
		o.redirectedPTY = wantPTY && (!stdinTTY || !xterm.IsTerminal(int(os.Stdout.Fd())))
	}
	if parsed.task.scope == taskMount {
		if err := applyMountLaunch(&o); err != nil {
			return 1, err
		}
	}
	if len(o.argv) != 0 && !wantPTY {
		if parsed.terminalMode == "-t" {
			fmt.Fprintln(os.Stderr, "Pseudo-terminal will not be allocated because stdin is not a terminal.")
		}
		if parsed.has("--breakaway") {
			return runBreakaway(o)
		}
		code, err := runProgram(o)
		if err == nil && code == 0 {
			auditAction("program_completed", parsed.command)
		}
		return code, err
	}
	if len(o.argv) == 0 && parsed.command == "start" {
		host := cleanText(o.host)
		if o.local {
			host = taskManagerLabel()
		}
		launch := termui.Launch{
			Host: host, Directory: o.startupDirectory, Name: o.session,
			Args: o.argv, Pinned: o.pin, DefaultShellOnly: o.noLogin || o.noProfile,
		}
		confirmed, err := launch.Review()
		if errors.Is(err, termui.ErrTerminalRequired) {
			return 1, usage("start requires an interactive terminal")
		}
		if err != nil {
			return 1, err
		}
		if !confirmed {
			return 0, nil
		}
		o.argv = launch.Args
	}
	return executeShellCommand(o)
}

func runTargetCommand(parsed cliArguments) (int, error) {
	if parsed.command == "kill" {
		if parsed.has("--all") {
			return runKillAll(options{host: parsed.task.host, ssh: parsed.ssh}, parsed.has("--reset"))
		}
		return runTaskStops(parsed)
	}
	target, err := selectCLITask(parsed)
	if err != nil {
		return 2, err
	}
	o, err := shellOptions(parsed, target)
	if err != nil {
		return 2, err
	}
	return executeShellCommand(o)
}

type exitStatusError interface {
	error
	ExitStatus() int
}

func shellOptions(parsed cliArguments, target selectedTask) (options, error) {
	command := parsed.command
	o := options{command: command, auditCommand: command}
	creating := command == "shell" || command == "start"
	if creating {
		o.command = "sh" // Shell requests use the existing protocol operation.
	}
	o.ssh, o.local = parsed.ssh, parsed.task.scope != taskSSH && parsed.task.scope != taskMount
	o.portOverrideOnly = parsed.has("-p") && len(sshio.RouteArgs(parsed.ssh)) == 2
	o.noEscape = parsed.has("--no-escape")
	o.argv = parsed.argv
	o.pin = parsed.has("--live-on")
	o.noLogin = parsed.has("--no-login")
	o.noProfile = parsed.has("--no-profile")
	o.host, o.session = parsed.task.host, parsed.task.ref
	if creating {
		o.startupDirectory, o.session = parsed.startupDirectory, parsed.value("--name", "")
	}
	if o.local {
		o.host = "local"
	}

	if target.Ref.ID != 0 {
		o.selectedID, o.instance, o.hosted = target.Ref.ID, target.instance(), target.Hosted
		switch {
		case target.Connection != nil:
			o.host, o.session, o.local = target.Connection.Host, target.Ref.ID.String(), false
			applyConnectionOptions(&o, *target.Connection)
		case target.RemoteHost != "":
			o.host, o.session, o.local = target.RemoteHost, target.Ref.ID.String(), false
		default:
			o.host, o.session, o.local = "local", target.Name, true
		}
	}
	if o.local && (len(o.ssh) > 0) {
		return o, usage("local shells do not accept SSH options")
	}

	if parsed.task.scope != taskMount && (o.host != "" || o.command != "attach") {
		if err := validSSHDestination(o.host); err != nil {
			return o, err
		}
	}
	if o.session == "" {
		return o, nil
	}
	return o, validSession(o.session)
}

type options struct {
	sourceShell      TaskID // Task ID of the shell that invoked this SSH client.
	redirectedPTY    bool
	hostInfo         hostInfo
	hold             *clientTransport
	fromTree         string
	recovering       bool
	reconnecting     bool
	reusable         *clientTransport
	handoffDone      func(context.Context, error) error
	routeParent      *options
	routeToken       string
	environment      []string
	hosted           bool
	host, session    string
	command          string
	auditCommand     string
	noEscape         bool
	ssh              []string
	argv             []string
	local            bool
	pin              bool
	noLogin          bool
	noProfile        bool
	selectedID       TaskID
	instance         TaskID
	portOverrideOnly bool
	sshDirectory     string
	mountDestination *sshio.Destination
	startupDirectory string
}

func executeShellCommand(o options) (int, error) {
	if o.local {
		// A local command console can outlive its last attached session.
		stop, err := leaseActivity(leaseRequest{Kind: "heartbeat"})
		if err != nil {
			return 1, err
		}
		defer stop()
	}
	if o.command == "attach" && o.selectedID == 0 {
		var err error
		if o.local && o.session == "" {
			err = resolveDetachedAttach(&o, shellIDFromEnvironment())
		} else if !o.local {
			err = applyRecentConnection(&o)
		}
		if err != nil {
			return 1, err
		}
	}
	if !o.local {
		o.sourceShell = shellIDFromEnvironment()
		return runClient(o)
	}
	if handled, err := handoffShell(o); handled {
		if err != nil {
			return 1, err
		}
		auditAction("shell_handoff_accepted", o.auditCommand)
		return 0, nil
	}

	return runLocalCommand(o)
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

// A colon before the first path separator qualifies a file endpoint.
func splitFileEndpoint(value string) (string, string, error) {
	if value == "" {
		return "", "", usage("empty file operand; use : to select a local path")
	}
	colon := strings.IndexByte(value, ':')
	slash := strings.IndexAny(value, "/\\")
	drive := colon == 1 && strings.HasPrefix(value[2:], "\\") && ((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z'))
	if colon < 0 || slash >= 0 && slash < colon || drive {
		return "", value, nil
	}
	return splitEndpoint(value)
}

func remoteCopyRequest(parsed cliArguments) (string, []string, string, error) {
	fail := func() (string, []string, string, error) {
		return "", nil, "", usage("use copy :SOURCE... ::[PATH] or copy ::[PATH] :DIRECTORY")
	}
	if len(parsed.ssh) != 0 {
		return "", nil, "", usage("remote copy requests inherit the attached connection")
	}
	args := parsed.operands
	first, firstPath, err := splitFileEndpoint(args[0])
	if err != nil {
		return "", nil, "", err
	}
	last, lastPath, err := splitFileEndpoint(args[len(args)-1])
	if err != nil {
		return "", nil, "", err
	}
	kind, sources, hint := "download", args[:len(args)-1], lastPath
	switch {
	case first == originHostKey && last == "" && len(args) == 2:
		kind, sources, hint = "upload", args[1:], firstPath
	case first == "" && last == originHostKey:
	default:
		return fail()
	}
	if len(hint) > 4096 || strings.ContainsAny(hint, "\x00\r\n") {
		return fail()
	}
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		host, path, err := splitFileEndpoint(source)
		if err != nil || host != "" || path == "-" || (path == "" && len(args) != 2) {
			return fail()
		}
		if path == "" {
			path = "."
		}
		paths = append(paths, path)
	}
	return kind, paths, hint, nil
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

func remoteMountRequest(parsed cliArguments) (operation, error) {
	sourceHost, source, err := splitFileEndpoint(parsed.operands[0])
	if err != nil {
		return operation{}, err
	}
	targetHost, hint, err := splitFileEndpoint(parsed.operands[1])
	if err != nil {
		return operation{}, err
	}
	if sourceHost != "" || targetHost != originHostKey {
		return operation{}, usage("use mount :[DIRECTORY] ::[MOUNTPOINT]")
	}
	if source == "" {
		source = "."
	}
	if len(parsed.ssh) != 0 {
		return operation{}, usage("remote mount requests inherit the attached connection")
	}
	for name := range parsed.values {
		if name != "--read-only" {
			return operation{}, usage("remote mount requests accept only --read-only")
		}
	}
	return operation{Kind: "mount", Path: source, LocalHint: hint, ReadOnly: parsed.has("--read-only")}, nil
}

// validSSHDestination applies to SSH aliases as well as user@host addresses.
func validSSHDestination(host string) error {
	if host == "" || strings.HasPrefix(host, "-") || strings.IndexFunc(host, func(r rune) bool { return r <= 32 || r == 127 }) >= 0 {
		return usage("invalid SSH destination")
	}
	return nil
}

type copyEndpoint struct {
	contentsOnly bool
	host, path   string
	stream       bool
}
type copyOptions struct {
	checksum    bool
	sources     []copyEndpoint
	target      copyEndpoint
	host        string
	sameMachine bool
	upload      bool
	recursive   bool
	ssh         []string
}

func directoryContents(name string) bool {
	return name == "" || name == "." || strings.HasSuffix(name, "/") || strings.HasSuffix(name, "/.")
}

func parseCopyEndpoint(value string) (copyEndpoint, error) {
	host, path, err := splitFileEndpoint(value)
	if err != nil {
		return copyEndpoint{}, err
	}
	switch host {
	case "":
		return copyEndpoint{contentsOnly: directoryContents(filepath.ToSlash(path)), path: path, stream: path == "-"}, nil
	case originHostKey:
		return copyEndpoint{}, usage(":: requires an attached sshore shell")
	}
	return copyEndpoint{contentsOnly: directoryContents(path), host: host, path: path}, nil
}

func parseCopyCommand(parsed cliArguments) (copyOptions, error) {
	o := copyOptions{ssh: parsed.ssh, checksum: parsed.has("--checksum"), recursive: parsed.has("-r")}
	var endpoints []copyEndpoint
	for _, a := range parsed.operands {
		e, err := parseCopyEndpoint(a)
		if err != nil {
			return o, err
		}
		endpoints = append(endpoints, e)
	}
	o.sources, o.target = endpoints[:len(endpoints)-1], endpoints[len(endpoints)-1]
	if len(o.sources) > maxRequestItems {
		return o, usage("at most %d files per copy", maxRequestItems)
	}
	sourceHost := o.sources[0].host
	for _, source := range o.sources {
		if source.host != sourceHost {
			return o, usage("all sources must be on the same machine")
		}
		if o.recursive && (source.stream || o.target.stream) {
			return o, usage("recursive copy requires filesystem paths")
		}
		if (source.path == "" || source.stream || o.target.stream) && len(o.sources) != 1 {
			return o, usage("empty sources and standard streams require exactly one source")
		}
		if (source.path == "" && o.target.stream) || (source.stream && o.target.path == "") {
			return o, usage("standard streams require an explicit file path")
		}
	}
	if sourceHost != "" && o.target.host != "" && sourceHost != o.target.host {
		return o, usage("copy between different SSH hosts is not supported")
	}
	o.host = cmp.Or(o.target.host, sourceHost)
	o.sameMachine = sourceHost == o.target.host
	o.upload = o.target.host != "" && !o.sameMachine
	defaultPath := func(host string) string {
		if host == "" {
			return "."
		}
		return "~"
	}
	o.sources[0].path = cmp.Or(o.sources[0].path, defaultPath(sourceHost))
	o.target.path = cmp.Or(o.target.path, defaultPath(o.target.host))
	return o, nil
}

func parseFTPOptions(parsed cliArguments) (ftpOptions, error) {
	host, remote, err := splitFileEndpoint(parsed.operands[0])
	if err != nil {
		return ftpOptions{}, err
	}
	targetHost, mountpoint, err := splitFileEndpoint(parsed.operands[1])
	if err != nil {
		return ftpOptions{}, err
	}
	var localSource string
	switch {
	case host != "" && host != originHostKey && targetHost == "":
		remote = cmp.Or(remote, "~")
	case host == "" && targetHost != "" && targetHost != originHostKey:
		host, localSource, remote = targetHost, cmp.Or(remote, "."), "/"
	default:
		return ftpOptions{}, usage("use mount HOST:SOURCE :[MOUNTPOINT] or mount LOCAL HOST:[MOUNTPOINT]")
	}
	o := ftpOptions{
		Host: host, Remote: remote, Mountpoint: mountpoint, LocalSource: localSource,
		SSH:      parsed.ssh,
		ReadOnly: parsed.has("--read-only"), Stats: parsed.has("--stats"), LiveOn: parsed.has("--live-on"),
		IOTimeoutNanos: parsed.duration("--io-timeout", defaultMountIOTimeout).Nanoseconds(), StartupTimeoutNanos: parsed.duration("--startup-timeout", 0).Nanoseconds(),
	}
	if o.LiveOn && o.LocalSource != "" {
		return ftpOptions{}, usage("--live-on requires a mountpoint on the client")
	}
	if strings.ContainsRune(o.Remote, 0) || strings.ContainsRune(o.Mountpoint, 0) || strings.ContainsRune(o.LocalSource, 0) {
		return o, usage("invalid mount path")
	}
	return o, nil
}

func runMount(parsed cliArguments) (int, error) {
	if currentShell().Hosted {
		op, err := remoteMountRequest(parsed)
		if err != nil {
			return 2, err
		}
		op.Path, err = sys.Abs(op.Path)
		if err != nil {
			return 1, err
		}
		info, err := os.Stat(op.Path)
		if err != nil {
			return 1, err
		}
		if !info.IsDir() {
			return 1, fmt.Errorf("mount source must be a directory")
		}
		return requestOperations([]operation{op})
	}

	o, err := parseFTPOptions(parsed)
	if err != nil {
		return 2, err
	}
	return executeMount(o)
}

func runCopy(parsed cliArguments) (int, error) {
	if parsed.has("--checksum") && !parsed.has("-r") {
		return 2, usage("--checksum requires -r")
	}
	attached := currentShell().Hosted
	if attached && (strings.HasPrefix(parsed.operands[0], "::") ||
		strings.HasPrefix(parsed.operands[len(parsed.operands)-1], "::")) {
		kind, paths, hint, err := remoteCopyRequest(parsed)
		if err != nil {
			return 2, err
		}
		ops, err := prepareFileRequest(kind, paths, hint, parsed.has("-r"))
		if err != nil {
			return 1, err
		}
		for i := range ops {
			ops[i].Checksum = parsed.has("--checksum")
		}
		return requestOperations(ops)
	}
	o, err := parseCopyCommand(parsed)
	if err != nil {
		return 2, err
	}
	if attached && !o.sameMachine {
		return 2, usage("use copy :SOURCE... ::[PATH] or copy ::[PATH] :DIRECTORY")
	}
	return executeCopyCommand(o)
}

func runEndpointForward(parsed cliArguments) (int, error) {
	attached := currentShell().Hosted
	if attached && (len(parsed.ssh) != 0 || parsed.has("--retries")) {
		return 2, usage("remote forward requests inherit the attached connection")
	}
	host, rules, err := parseForwardRules(parsed.operands, attached)
	if err != nil {
		return 2, err
	}
	for i := range rules {
		rules[i].UDP = parsed.has("--udp")
	}
	if attached {
		return requestOperations(forwardOperations(rules))
	}
	return startForwards(host, parsed.ssh, parsed.integer("--retries"), rules)
}

func cleanText(s string) string { return termui.CleanText(s) }

type reviewPromptReader interface {
	ReadPath(string, termui.PathOptions) (string, error)
}

func readForwardPort(input *termui.Input, rule ports.Rule) (int, error) {
	initial := strconv.Itoa(cmp.Or(rule.LocalPort, rule.RemotePort))
	prompt := localForwardPortLabel(rule.Reverse) + " (Enter to approve, Ctrl-C to cancel): "
	for {
		line, err := input.ReadPrefilled(prompt, false, initial)
		if err != nil {
			return 0, fmt.Errorf("approval cancelled: %w", err)
		}
		port, err := parsePort(strings.TrimSpace(line))
		if err == nil {
			return port, nil
		}
		logutil.New(os.Stdout).Warn(cleanText(err.Error()))
	}
}

func readApprovalPath(input reviewPromptReader, prompt, defaultPath string, validate func(string) (string, error)) (string, error) {
	return readReviewPath(input, prompt, defaultPath, false, func(path string) (string, error) {
		path, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		return validate(path)
	})
}

func readReviewPath(input reviewPromptReader, prompt, initial string, allowEmpty bool, validate func(string) (string, error)) (string, error) {
	path, err := input.ReadPath(prompt, termui.PathOptions{Initial: initial, AllowEmpty: allowEmpty, Validate: validate})
	if err != nil {
		return "", fmt.Errorf("approval cancelled: %w", err)
	}
	return path, nil
}
