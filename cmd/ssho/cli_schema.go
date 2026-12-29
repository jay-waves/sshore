package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/wsl"
)

// Aliases resolve only command names, never operands or SSH arguments.
var commandAliases = make(map[string]string)

func canonicalCommand(name string) string {
	return cmp.Or(commandAliases[name], name)
}

// parseCommandLine splits literal arguments entered in the command console.
// Single quotes enclose literal text, and double quotes accept Go string escapes.
func parseCommandLine(line string) ([]string, error) {
	var argv []string
	for line = strings.TrimSpace(line); line != ""; {
		end := strings.IndexFunc(line, unicode.IsSpace)
		if end < 0 {
			end = len(line)
		}
		arg := line[:end]
		switch line[0] {
		case '"':
			quoted, err := strconv.QuotedPrefix(line)
			if err != nil {
				return nil, errors.New("Close double quotes and use valid escapes inside them.")
			}
			end = len(quoted)
			arg, _ = strconv.Unquote(quoted)
		case '\'':
			value, _, ok := strings.Cut(line[1:], "'")
			if !ok {
				return nil, errors.New("Close single quotes.")
			}
			arg, end = value, len(value)+2
		default:
			if strings.ContainsRune(arg, '"') {
				return nil, errors.New("Put double quotes around the entire argument.")
			}
		}
		next := line[end:]
		line = strings.TrimLeftFunc(next, unicode.IsSpace)
		if line != "" && line == next {
			return nil, errors.New("Separate arguments with spaces.")
		}
		if strings.ContainsRune(arg, 0) || len(argv) == 0 && arg == "" {
			return nil, errors.New("Use a nonempty program name and arguments without NUL.")
		}
		argv = append(argv, arg)
	}
	return argv, nil
}

// Options without a value label are switches.
var optionValues = map[string]string{
	"-p": "PORT", "-J": "HOST", "-i": "FILE", "-F": "FILE",
	"--ttl": "DURATION", "--count": "N",
}

type cliSpec struct {
	flags, aliases    []string
	ssh               bool
	min, max          int
	selector          cliSelectorKind
	group             cliGroup
	summary           string
	operands, example string
	run               func(cliArguments) (int, error)
}

type disabledSSHOption struct {
	value  bool
	reason string
}

var disabledSSHOptions = map[string]disabledSSHOption{
	"-A": {reason: "agent forwarding"},
	"-B": {value: true, reason: "binding to a local network interface"},
	"-C": {reason: "SSH compression"},
	"-D": {value: true, reason: "OpenSSH port forwarding; use ssho tunnel"},
	"-E": {value: true, reason: "separate SSH log files"},
	"-e": {value: true, reason: "SSH escape character; use ssho terminal options"},
	"-f": {reason: "backgrounding; ssho manages task lifetime"},
	"-G": {reason: "printing OpenSSH configuration"},
	"-g": {reason: "exposing forwarded ports to remote hosts"},
	"-I": {value: true, reason: "PKCS#11 providers"},
	"-K": {reason: "GSSAPI authentication"},
	"-k": {reason: "GSSAPI credential delegation"},
	"-L": {value: true, reason: "OpenSSH port forwarding; use ssho tunnel"},
	"-M": {reason: "OpenSSH connection multiplexing; ssho manages sessions"},
	"-N": {reason: "omitting the remote service command"},
	"-n": {reason: "ignoring stdin"},
	"-O": {value: true, reason: "OpenSSH connection multiplexing; ssho manages sessions"},
	"-P": {value: true, reason: "OpenSSH configuration tags"},
	"-Q": {value: true, reason: "querying OpenSSH implementation algorithms"},
	"-R": {value: true, reason: "OpenSSH port forwarding; use ssho tunnel local HOST"},
	"-S": {value: true, reason: "OpenSSH connection multiplexing; ssho manages sessions"},
	"-s": {reason: "SSH subsystem mode; ssho uses its service protocol"},
	"-V": {reason: "use ssho --version"},
	"-W": {value: true, reason: "raw SSH TCP forwarding; use ssho tunnel"},
	"-w": {value: true, reason: "SSH tunnel devices; use ssho tunnel"},
	"-X": {reason: "X11 forwarding"},
	"-x": {reason: "X11 forwarding is unavailable"},
	"-Y": {reason: "trusted X11 forwarding"},
	"-y": {reason: "syslog SSH logging"},
	"-Z": {reason: "listing authentication keys"},
}

type cliSelectorKind uint8

const (
	cliNoSelector cliSelectorKind = iota
	cliHostSelector
	cliStartupSelector
	cliAttachSelector
	cliKillSelector
)

func (s cliSpec) acceptsOption(name string) bool {
	return slices.Contains(s.flags, name) ||
		name == "-v" || name == "--verbose" || s.ssh && slices.Contains([]string{"-p", "-J", "-i", "-F"}, name)
}

type cliArguments struct {
	command          string
	task             taskSelector
	startupDirectory string
	wslDistribution  string
	operands         []string
	flags            map[string]bool
	ttl              time.Duration
	count            int
	ssh              []string
	argv             []string
	terminalMode     string
	killTargets      []taskSelector
}

type taskScope uint8

const (
	taskLocal taskScope = iota
	taskKnown
	taskSSH
	taskMount
)

type taskSelector struct {
	scope     taskScope
	host, ref string
}

func (a cliArguments) has(name string) bool { return a.flags[name] }
func (a cliArguments) operand(index int) string {
	if index < len(a.operands) {
		return a.operands[index]
	}
	return ""
}

// The literal suffix ends CLI and SSH option parsing.
func (spec cliSpec) parse(args []string, command string) (cliArguments, error) {
	a := cliArguments{command: command, flags: make(map[string]bool)}
	var literalArgs []string
	var sshOptionsUsed struct{ port, jump bool }
	end := slices.Index(args, "--")
	if end >= 0 {
		literalArgs, args = args[end+1:], args[:end]
	}
	if slices.Contains(args, "--help") {
		return a, errHelp
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "" {
			return a, usage("empty argument")
		}
		if arg == "--ssh" {
			return a, usage("--ssh has been removed; put supported SSH options directly on the command")
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			a.operands = append(a.operands, arg)
			continue
		}
		name, value, attached := strings.Cut(arg, "=")
		if name == "--verbose" {
			name = "-v"
		}
		found := spec.acceptsOption(name)
		if !found && spec.ssh {
			if option, disabled := disabledSSHOptions[arg[:2]]; disabled && (len(arg) == 2 || option.value) {
				return a, usage("SSH option %s is disabled: %s", arg[:2], option.reason)
			}
			short, suffix, n := sshio.SplitOption(args[i:])
			if short != "" {
				if spec.acceptsOption(short) {
					name, value, attached, found = short, suffix, n == 1, true
				} else {
					if n == 0 || suffix == "--" {
						return a, usage("missing value for %s", short)
					}
					a.ssh = append(a.ssh, args[i:i+n]...)
					sshOptionsUsed.port = sshOptionsUsed.port || sshio.PortOption(short, suffix)
					sshOptionsUsed.jump = sshOptionsUsed.jump || short == "-J" || short == "-o" && sshio.ConfigKey(suffix) == "proxyjump"
					i += n - 1
					continue
				}
			}
		}
		if !found {
			return a, usage("unsupported option: %s", name)
		}
		if a.has(name) {
			return a, usage("%s may only be specified once", name)
		}
		if optionValues[name] != "" {
			if !attached {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "--") ||
					!strings.HasPrefix(name, "--") && strings.HasPrefix(args[i], "-") {
					return a, usage("missing value for %s", name)
				}
				value = args[i]
			}
			if value == "" {
				return a, usage("missing value for %s", name)
			}
		} else if attached {
			return a, usage("%s does not accept a value", name)
		}
		if name != "-i" {
			a.flags[name] = true
		}
		switch name {
		case "--ttl":
			ttl, err := time.ParseDuration(value)
			if err != nil || ttl <= 0 {
				return a, usage("--ttl requires a positive duration such as 30s, 60m or 2h")
			}
			a.ttl = ttl
		case "--count":
			count, err := strconv.ParseUint(value, 10, 16)
			if err != nil || count == 0 || count > 1000 {
				return a, usage("--count requires a count from 1 to 1000")
			}
			a.count = int(count)
		case "-p":
			if port, err := strconv.ParseUint(value, 10, 16); err != nil || port == 0 {
				return a, usage("-p requires a port from 1 to 65535")
			}
			fallthrough
		case "-J", "-F", "-i":
			a.ssh = append(a.ssh, name, value)
		case "-4", "-6":
			a.ssh = append(a.ssh, name)
		}
	}
	if spec.selector == cliStartupSelector {
		if end >= 0 && (len(literalArgs) == 0 || literalArgs[0] == "") {
			return a, usage("expected -- followed by a command")
		}
		if end >= 0 && (a.has("--no-login") || a.has("--no-profile")) {
			return a, usage("--no-login and --no-profile apply only to an interactive shell")
		}
		a.argv = literalArgs
		for _, flag := range []string{"-t", "-tt", "-T"} {
			if a.has(flag) {
				if a.terminalMode != "" {
					return a, usage("-t, -tt and -T are mutually exclusive")
				}
				a.terminalMode = flag
			}
		}
		if a.terminalMode == "-T" && (a.has("--no-login") || a.has("--no-profile") || a.has("--no-escape")) {
			return a, usage("terminal options require a PTY")
		}
		if command != "screen" && len(a.argv) != 0 && a.terminalMode == "" && a.has("--no-escape") {
			return a, usage("--no-escape requires -t or -tt with -- PROGRAM")
		}
	} else {
		if slices.Contains(literalArgs, "") {
			return a, usage("empty argument")
		}
		a.operands = append(a.operands, literalArgs...)
	}
	var err error
	if a.has("-p") && sshOptionsUsed.port {
		return a, usage("-p cannot be combined with SSH -o Port")
	}
	if a.has("-J") && sshOptionsUsed.jump {
		return a, usage("-J cannot be combined with SSH -o ProxyJump")
	}
	if err := sshio.ValidateArgs(a.ssh); err != nil {
		return a, usage("%v", err)
	}
	if a.has("-4") && a.has("-6") {
		return a, usage("-4 and -6 are mutually exclusive")
	}
	if len(a.operands) < spec.min {
		return a, usage("not enough arguments for %s; see ssho %s --help", command, command)
	}
	if spec.max >= 0 && len(a.operands) > spec.max {
		return a, usage("unexpected argument: %s", a.operands[spec.max])
	}
	switch spec.selector {
	case cliHostSelector:
		return a, validateHostOperand(command, a.operand(0))
	case cliStartupSelector:
		a.task, a.startupDirectory, err = parseStartupDestination(a.operand(0))
	case cliAttachSelector:
		a.task, err = parseAttachTarget(a.operand(0))
	case cliKillSelector:
		err = parseKillTargets(&a)
	}
	if err == nil && a.task.scope == taskLocal && len(a.ssh) != 0 && spec.selector != cliNoSelector {
		err = usage("local tasks do not accept SSH options")
	}
	if err == nil && a.task.scope == taskMount && len(a.ssh) != len(sshio.DiagnosticOptions(a.ssh)) {
		err = usage("mounted directories use the mount's saved SSH route")
	}
	if err == nil && a.has("--breakaway") && (a.task.scope != taskLocal || len(a.argv) == 0 || a.terminalMode == "-t" || a.terminalMode == "-tt") {
		err = usage("--breakaway requires a local command without a PTY")
	}
	return a, err
}

// Reserve the origin prefix even where a bare SSH host is accepted.
func isBareSSHHost(ref string) bool {
	if !strings.Contains(ref, ":") {
		return true
	}
	address := ref
	if _, after, ok := strings.Cut(ref, "@"); ok {
		address = after
	}
	if !strings.HasPrefix(ref, originEndpointPrefix) && net.ParseIP(address) != nil {
		return true
	}
	if strings.HasSuffix(address, "]") {
		_, err := endpointHost(ref)
		return err == nil
	}
	return false
}

func splitHostProtocol(ref string) (string, string) {
	index := strings.LastIndexByte(ref, ':')
	if index < 0 {
		return ref, "tcp"
	}
	host, protocol := ref[:index], ref[index+1:]
	if protocol != "tcp" && protocol != "udp" {
		return ref, "tcp"
	}
	return host, protocol
}

func validateHostOperand(command, ref string) error {
	if !isBareSSHHost(ref) || strings.ContainsAny(ref, "/\\") {
		return usage("%s requires an SSH host", command)
	}
	return validSSHDestination(ref)
}

func parseStartupDestination(ref string) (taskSelector, string, error) {
	if runtime.GOOS == "windows" {
		if _, _, ok := wsl.ParseUNC(ref); ok {
			return taskSelector{scope: taskMount}, strings.TrimSuffix(ref, ":"), nil
		}
	}
	if ref == "" || isBareSSHHost(ref) {
		target, err := parseTaskAccount(ref)
		return target, "", err
	}
	if local, ok := mountedStartupPath(ref); ok {
		if len(local) > 4096 || strings.ContainsAny(local, "\x00\r\n") {
			return taskSelector{}, "", usage("invalid mounted directory %q", local)
		}
		return taskSelector{scope: taskMount}, local, nil
	}
	host, path, err := splitEndpoint(ref)
	if err != nil {
		return taskSelector{}, "", err
	}
	if host == originHostKey {
		return taskSelector{}, "", usage("select : or an SSH host")
	}
	if path != "" && !sys.ValidStartupPath(path) {
		return taskSelector{}, "", usage("invalid startup path %q; use an absolute path, ./ or ../", path)
	}
	if host == "" {
		return taskSelector{}, path, nil
	}
	return taskSelector{scope: taskSSH, host: host}, path, nil
}

// A native path separator before the colon distinguishes a mount from HOST:.
func mountedStartupPath(ref string) (string, bool) {
	local, ok := strings.CutSuffix(ref, ":")
	if !ok {
		return "", false
	}
	// Preserve HOST:/PATH when HOST is a single letter. A Windows drive
	// uses its native backslash here, including C:\: for a drive root.
	if hasDriveVolume(local) && len(local) > 2 && local[2] == '\\' {
		return local, true
	}
	for i := 0; i < len(local); i++ {
		if local[i] == ':' {
			return "", false
		}
		if os.IsPathSeparator(local[i]) {
			return local, true
		}
	}
	return local, local == "." || local == ".."
}

func hasDriveVolume(name string) bool {
	volume := filepath.VolumeName(name)
	return len(volume) == 2 && volume[1] == ':'
}

func taskIDOperand(ref string) string {
	if isTaskIDPrefix(ref) {
		return strings.ToLower(ref)
	}
	return ""
}

func parseAttachTarget(ref string) (taskSelector, error) {
	if id := taskIDOperand(ref); id != "" {
		return taskSelector{scope: taskKnown, ref: id}, nil
	}
	target, err := parseTaskAccount(ref)
	if err != nil {
		return taskSelector{}, usage("attach expects a task ID or host: %s", err)
	}
	return target, nil
}

func parseKillTargets(a *cliArguments) error {
	if a.has("--all") {
		if len(a.operands) > 1 {
			return usage("unexpected argument: %s", a.operands[1])
		}
		var err error
		a.task, err = parseTaskAccount(a.operand(0))
		return err
	}
	if a.has("--reset") {
		return usage("--reset requires --all")
	}
	if len(a.operands) == 0 {
		return usage("kill requires a task ID; use kill HOST --all for a remote account")
	}
	for _, ref := range a.operands {
		id := taskIDOperand(ref)
		if id == "" {
			return usage("kill requires a task ID; use kill HOST --all for a remote account")
		}
		a.killTargets = append(a.killTargets, taskSelector{scope: taskKnown, ref: id})
	}
	a.task = a.killTargets[0]
	return nil
}

func parseTaskAccount(ref string) (taskSelector, error) {
	if ref == "" {
		return taskSelector{}, nil
	}
	if !isBareSSHHost(ref) || strings.ContainsAny(ref, "/\\") {
		return taskSelector{}, usage("invalid host")
	}
	return taskSelector{scope: taskSSH, host: ref}, validSSHDestination(ref)
}

type cliGroup uint8

const (
	groupShell cliGroup = iota
	groupSSH
	groupPlan9
	groupTask
	groupAccount
)

var cliGroupNames = [...]string{
	groupShell:   "Shells",
	groupSSH:     "SSH",
	groupPlan9:   "Plan 9",
	groupTask:    "Tasks",
	groupAccount: "Account maintenance",
}

var cliCommands map[string]cliSpec

func init() {
	startup := []string{"--no-escape", "--no-login", "--no-profile", "-t", "-tt"}
	cliCommands = map[string]cliSpec{
		"shell": {
			run: runShell, group: groupShell, summary: "Open a managed shell", aliases: []string{"sh", "go"},
			selector: cliStartupSelector, ssh: true, max: 1, flags: append(startup, "-T", "--breakaway"),
			operands: "[HOST[:PATH]] [-- PROGRAM [ARGS...]]", example: "work --no-profile",
		},
		"screen": {
			run: runShell, group: groupShell, summary: "Open a shell that survives disconnects",
			selector: cliStartupSelector, ssh: true, max: 1, flags: startup,
			operands: "[HOST[:PATH]] [-- PROGRAM [ARGS...]]", example: "work",
		},
		"attach": {
			run: runAttach, group: groupShell, summary: "Resume a detached session", aliases: []string{"a"},
			selector: cliAttachSelector, ssh: true, max: 1, flags: []string{"--no-escape"},
			operands: "[ID|HOST]", example: "7afe22",
		},
		"detach": {
			run: runDetach, group: groupShell, summary: "Leave the current shell running", aliases: []string{"d"},
			flags: []string{"--ttl"}, example: "--ttl 2h",
		},
		"keygen": {
			run: runKeygen, group: groupSSH, summary: "Generate an ML-DSA-65 SSH key pair",
			max: 1, operands: "[PATH]", example: "~/.ssh/work_mldsa65",
		},
		"copy-id": {
			run: runCopyID, group: groupSSH, summary: "Install an SSH public key on a host",
			selector: cliHostSelector, ssh: true, min: 1, max: 1, flags: []string{"--windows-admins"},
			operands: "HOST", example: "work",
		},
		"ping": {
			run: runPing, group: groupSSH, summary: "Measure SSH connection time and latency",
			selector: cliHostSelector, ssh: true, min: 1, max: 1, flags: []string{"--count"},
			operands: "HOST", example: "work --count 20",
		},
		"list":   {run: runList, group: groupSSH, summary: "List known destinations", aliases: []string{"ls"}},
		"pslist": {run: runPSList, group: groupTask, summary: "Show task details", aliases: []string{"ps"}},
		"pstree": {run: runPstree, group: groupTask, summary: "Show shell relationships"},
		"kill": {
			run: runKill, group: groupTask, summary: "End tasks or shut down the account daemon",
			selector: cliKillSelector, ssh: true, max: -1, flags: []string{"--all", "--reset"},
			operands: "ID... | [HOST] --all [--reset]", example: "7afe22",
		},
		"mount": {
			run: runMount, group: groupPlan9, summary: "Mount a host directory", aliases: []string{"mnt"},
			ssh: true, min: 1, max: 2, flags: []string{"--read-only", "--no-reconnect"},
			operands: "SOURCE [TARGET]", example: "work:~/projects --read-only",
		},
		"tunnel": {
			run: runTunnel, group: groupPlan9, summary: "Route services through SSH or WSL", aliases: []string{"tun"},
			ssh: true, min: 1, max: 2, flags: []string{"-4", "-6", "--no-reconnect"},
			operands: "SOURCE[:IPv4][:tcp|udp|dns|quic] [TARGET]", example: "work:127.0.0.1:udp",
		},
		"lsof": {
			run: runPortList, group: groupPlan9, summary: "List local or remote listening ports",
			ssh: true, max: 1, operands: "[HOST[:PROTOCOL]]", example: "work:udp",
		},
		"daemon": {run: runDaemonCommand, group: groupAccount, summary: "Run the account daemon"},
	}
	for command, spec := range cliCommands {
		for _, alias := range spec.aliases {
			commandAliases[alias] = command
		}
	}
}

func showHelp(command string, w io.Writer) error {
	var out strings.Builder
	if command != "" {
		spec := cliCommands[command]
		fmt.Fprintf(&out, "%s\n\nUsage: ssho %s", spec.summary, command)
		if spec.ssh {
			out.WriteString(" [SSH OPTIONS]")
		}
		if spec.operands != "" {
			out.WriteString(" " + spec.operands)
		}
		out.WriteByte('\n')
		for _, flag := range spec.flags {
			fmt.Fprintf(&out, "  %s\n", strings.TrimSpace(flag+" "+optionValues[flag]))
		}
		if spec.example != "" {
			fmt.Fprintf(&out, "\nExample: ssho %s %s\n", command, spec.example)
		}
		if spec.ssh {
			out.WriteString("\nSee ssho --help for SSH options.\n")
		}
	} else {
		out.WriteString("Usage: ssho COMMAND [ARGS]\n")
		names := slices.Sorted(maps.Keys(cliCommands))
		for group, title := range cliGroupNames {
			fmt.Fprintf(&out, "\n%s\n", title)
			for _, name := range names {
				spec := cliCommands[name]
				if int(spec.group) != group {
					continue
				}
				if len(spec.aliases) > 0 {
					name += " (" + strings.Join(spec.aliases, ", ") + ")"
				}
				fmt.Fprintf(&out, "  %-16s %s\n", name, spec.summary)
			}
		}
		out.WriteString(`
  ssho COMMAND --help   Usage and options
  ssho --version        Release version

In a shell, Ctrl+B s opens the command console and Ctrl+B d detaches.

SSH options
  -4, -6        Select the SSH address family
  -a            Keep agent forwarding disabled (default)
  -b ADDRESS    Bind the local connection to a source address
  -p PORT       SSH port
  -J HOST       Jump host
  -l USER       Remote user
  -i FILE       Identity file (repeatable)
  -F FILE       Config file; -F none uses built-in defaults
  -c LIST       Cipher list
  -m LIST       MAC list
  -o KEY=VALUE  SSH configuration option, e.g. -o ConnectTimeout=5
  -q            Suppress SSH progress diagnostics
  -v, --verbose Debug output and SSH connection diagnostics
  -vv, -vvv     Increase SSH diagnostic verbosity
HOST may be an alias from ~/.ssh/config. Use a terminal for prompts.
Specify -p, -J and -F only once.
`)
	}
	_, err := io.WriteString(w, out.String())
	return err
}
