package main

import (
	"errors"
	"fmt"
	"io"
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
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/jay-waves/sshore/internal/wsl"
)

// Aliases resolve only command names, never operands or SSH arguments.
var commandAliases = make(map[string]string)

func canonicalCommand(name string) string {
	if command, ok := commandAliases[name]; ok {
		return command
	}
	return name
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

type cliValue uint8

const (
	cliBool cliValue = iota
	cliText
	cliDuration
	cliPort
	cliPingCount
)

// Options listed by a command are switches unless they take a value here.
var cliValueOptions = map[string]cliValue{
	"--name": cliText, "-p": cliPort, "-J": cliText, "-i": cliText, "-F": cliText,
	"--io-timeout": cliDuration, "--startup-timeout": cliDuration,
	"--count": cliPingCount,
}

type cliSpec struct {
	flags, aliases      []string
	ssh, acceptsCommand bool
	min, max            int
	selector            cliSelectorKind
	group               cliGroup
	summary             string
	hasHelp             bool
	examples            string
	run                 func(cliArguments) (int, error)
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

func isDisabledSSHOption(arg string) (string, bool) {
	for name, option := range disabledSSHOptions {
		if arg == name || option.value && strings.HasPrefix(arg, name) && len(arg) > len(name) {
			return option.reason, true
		}
	}
	return "", false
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
	values           map[string]string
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
	scope           taskScope
	host, ref, name string
}

func (a cliArguments) has(name string) bool { _, ok := a.values[name]; return ok }
func (a cliArguments) value(name, fallback string) string {
	if v, ok := a.values[name]; ok {
		return v
	}
	return fallback
}
func (a cliArguments) operand(index int) string {
	if index < len(a.operands) {
		return a.operands[index]
	}
	return ""
}
func (a cliArguments) duration(name string, fallback time.Duration) time.Duration {
	if !a.has(name) {
		return fallback
	}
	value, _ := time.ParseDuration(a.values[name])
	return value
}
func (a cliArguments) integer(name string) int {
	value, _ := strconv.Atoi(a.values[name])
	return value
}

func validateCLIValue(name, value string, kind cliValue) error {
	switch kind {
	case cliDuration:
		d, err := time.ParseDuration(value)
		if err != nil || d < 0 {
			return usage("%s requires a nonnegative duration", name)
		}
	case cliPort:
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 65535 || strings.Trim(value, "0123456789") != "" {
			return usage("%s requires a port from 1 to 65535", name)
		}
	case cliPingCount:
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 1000 || strings.Trim(value, "0123456789") != "" {
			return usage("%s requires a count from 1 to 1000", name)
		}
	}
	if name == "--name" {
		return validAlias(value)
	}
	return nil
}

// The literal suffix ends CLI and SSH option parsing.
// Parse every option before starting work or reading state.
func (spec cliSpec) parse(args []string, command string) (cliArguments, error) {
	a := cliArguments{command: command, values: make(map[string]string)}
	var literalArgs []string
	var sshOptionsUsed struct{ port, jump bool }
	end := slices.Index(args, "--")
	if end >= 0 {
		literalArgs, args = args[end+1:], args[:end]
	}
	if spec.hasHelp {
		for _, arg := range args {
			if arg == "--help" || arg == "-h" {
				return a, errHelp
			}
		}
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "" {
			return a, usage("empty argument")
		}
		if arg == "--tldr" {
			return a, usage("use ssho %s --tldr without other arguments", command)
		}
		if arg == "--ssh" {
			return a, usage("--ssh has been removed; put supported SSH options directly on the command")
		}
		if arg == "--help" || arg == "-h" {
			return a, errHelp
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			a.operands = append(a.operands, arg)
			continue
		}
		if spec.ssh && !spec.acceptsOption(arg) {
			if reason, disabled := isDisabledSSHOption(arg); disabled {
				return a, usage("SSH option %s is disabled: %s", arg[:2], reason)
			}
		}
		name, value, attached := strings.Cut(arg, "=")
		if name == "--verbose" {
			name = "-v"
		}
		found := spec.acceptsOption(name)
		if !found && spec.ssh {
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
		kind := cliValueOptions[name]
		if kind != cliBool {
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
		if name == "-i" {
			a.ssh = append(a.ssh, "-i", value)
			continue
		}
		a.values[name] = value
		if name == "-p" || name == "-J" || name == "-F" {
			a.ssh = append(a.ssh, name, value)
		}
		if spec.ssh && (name == "-4" || name == "-6") {
			a.ssh = append(a.ssh, name)
		}
		if err := validateCLIValue(name, value, kind); err != nil {
			return a, err
		}
	}
	if spec.acceptsCommand {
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
		if a.terminalMode == "-T" && len(a.argv) == 0 {
			return a, usage("-T requires -- COMMAND")
		}
		if len(a.argv) != 0 && a.terminalMode != "-t" && a.terminalMode != "-tt" {
			for _, flag := range []string{"--live-on", "--name", "--no-escape"} {
				if a.has(flag) {
					return a, usage("%s requires -t or -tt with -- PROGRAM", flag)
				}
			}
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
		if len(a.operands) > 0 {
			return a, validateHostOperand(command, a.operand(0))
		}
		if len(a.ssh) > 0 {
			return a, usage("%s SSH options require a host", command)
		}
	case cliStartupSelector:
		a.task, a.startupDirectory, err = parseStartupDestination(a.operand(0))
	case cliAttachSelector:
		a.task, err = parseAttachTarget(a.operand(0))
	case cliKillSelector:
		err = parseKillTargets(&a)
	}
	if err == nil && a.task.scope == taskLocal && (len(a.ssh) != 0) && spec.selector != cliNoSelector {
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
	if path != "" && !tmux.ValidStartupPath(path) {
		return taskSelector{}, "", usage("invalid startup path %q; use an absolute path, ./ or ../; use --name for a task name", path)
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
		return taskSelector{}, usage("attach expects a task ID, name or host: %s", err)
	}
	if target.scope == taskSSH && validAlias(ref) == nil {
		target.name = ref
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
		return usage("kill requires a task ID or name; use kill HOST --all for a remote account")
	}
	for _, ref := range a.operands {
		switch id := taskIDOperand(ref); {
		case id != "":
			a.killTargets = append(a.killTargets, taskSelector{scope: taskKnown, ref: id})
		case validAlias(ref) == nil:
			a.killTargets = append(a.killTargets, taskSelector{scope: taskKnown, name: ref})
		default:
			return usage("kill requires a task ID or name; use kill HOST --all for a remote account")
		}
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

const helpFooter = `  ssho COMMAND --help   Usage and options
  ssho COMMAND --tldr   Quick start with examples
  ssho --version        Release version

In a shell, Ctrl+B s opens the command console and Ctrl+B d detaches.
`

const connectionFlags = "--no-escape"
const terminalStartupFlags = connectionFlags + " --name --live-on --no-login --no-profile"

var cliCommands map[string]cliSpec

func init() {
	cliCommands = map[string]cliSpec{
		"": {
			flags: []string{"--version"},
			examples: `Open a remote shell
  ssho shell work

Resume a detached task shown by ssho pslist
  ssho attach 7afe22

Mount a remote home directory
  ssho mount work

Run ssho COMMAND --tldr for more examples.
`,
		},
		"keygen": {
			run: runKeygen, group: groupSSH, summary: "Generate an Ed25519 SSH key pair",
			max:     1,
			hasHelp: true,
			examples: `Create an SSH key at the default path
  ssho keygen

Create a key at a separate path
  ssho keygen ~/.ssh/work_ed25519
`,
		},
		"copy-id": {
			run: runCopyID, selector: cliHostSelector, group: groupSSH, summary: "Install an SSH public key on a host",
			ssh: true, min: 1, max: 1, flags: []string{"--windows-admins"},
			hasHelp:  true,
			examples: "Install a key selected from SSH IdentityFile settings\n  ssho copy-id work\n\nUse the shared authorized_keys file for Windows administrators\n  ssho copy-id work --windows-admins\n",
		},
		"ping": {
			run: runPing, selector: cliHostSelector, group: groupSSH, summary: "Measure SSH connection time and latency",
			ssh: true, min: 1, max: 1, flags: []string{"--count"},
			hasHelp:  true,
			examples: "Measure latency to an SSH host\n  ssho ping work --count 20\n",
		},
		"stats": {
			run: runStats, selector: cliHostSelector, group: groupPlan9, summary: "Show a host resource overview",
			ssh: true, max: 1,
			hasHelp:  true,
			examples: "Show this host's OS, CPU, uptime and memory\n  ssho stats\n\nShow an SSH host or WSL distribution\n  ssho stats work\n",
		},
		"shell": {
			run: runShell, selector: cliStartupSelector, group: groupShell, summary: "Open a managed shell", aliases: []string{"sh", "go"},
			ssh: true, acceptsCommand: true, max: 1, flags: strings.Fields(terminalStartupFlags + " -t -tt -T --breakaway"),
			hasHelp: true,
			examples: `Open a remote shell from ~/.ssh/config
  ssho shell work

Keep a named shell running after disconnect
  ssho shell work --name build --live-on

Open WSL directly from Windows
  ssho shell Ubuntu22

Run a command in WSL; Windows C: is at /mnt/c
  ssho shell Ubuntu22 -- 'ls /mnt/c/Users'

Skip optional startup files with --no-profile; keep the session with --live-on
  ssho shell work --no-profile --live-on
`,
		},
		"attach": {
			run: runAttach, selector: cliAttachSelector, group: groupShell, summary: "Resume a detached session", aliases: []string{"a"},
			ssh: true, max: 1, flags: strings.Fields(connectionFlags),
			hasHelp: true,
			examples: `Resume the latest eligible local session
  ssho attach

Resume a detached session by ID
  ssho attach 7afe22
`,
		},
		"detach": {
			run: runDetach, group: groupShell, summary: "Pin and leave the current shell", aliases: []string{"d"},
			max:      1,
			hasHelp:  true,
			examples: "Detach and keep the shell for two hours\n  ssho detach 2h\n",
		},
		"pslist": {
			run: runPSList, group: groupTask, summary: "Show task details", aliases: []string{"ps"},
			hasHelp:  true,
			examples: "Find a task ID for attach or kill\n  ssho pslist\n",
		},
		"list": {
			run: runList, group: groupSSH, summary: "List known destinations", aliases: []string{"ls"},
			hasHelp:  true,
			examples: "List destinations available to ssho\n  ssho ls\n",
		},
		"pstree": {
			run: runPstree, group: groupTask, summary: "Show shell relationships",
			hasHelp:  true,
			examples: "Show local and remote shell relationships\n  ssho pstree\n",
		},
		"kill": {
			run: runKill, selector: cliKillSelector, group: groupTask, summary: "End tasks or shut down the account daemon",
			ssh: true, max: -1, flags: []string{"--all", "--reset"},
			hasHelp: true,
			examples: `Stop a task by ID from ssho pslist
  ssho kill 7afe22

Stop all local tasks; ssho asks before proceeding
  ssho kill --all

Reset account state after confirmation; logs and the installed program remain
  ssho kill --all --reset
`,
		},
		"mount": {
			run: runMount, selector: cliNoSelector, group: groupPlan9, summary: "Mount a host directory",
			aliases: []string{"mnt"}, ssh: true, min: 1, max: 2, flags: []string{"--name", "--read-only"},
			hasHelp: true,
			examples: `ssho mount SOURCE [TARGET]    TARGET defaults to local

Mount the remote filesystem root under ~/n/HOST
  ssho mount user@192.168.1.42
  ~/n/192.168.1.42/
  ├── c/  (remote C:)
  └── d/  (remote D:)

Mount the remote home with a short name; use --read-only to block writes
  ssho mount work:~ --name home
  ssho mount work:~/projects --name src --read-only

Export this client's home to the remote host under ~/n/CLIENT
  ssho mount local work

Export a local directory to an explicit SSH host
  ssho mount local:/srv/app work
`,
		},
		"tunnel": {
			run: runTunnel, selector: cliNoSelector, group: groupPlan9, summary: "Route services through SSH or WSL",
			aliases: []string{"tun"}, ssh: true, min: 1, max: 2, flags: []string{"--name", "-4", "-6"},
			hasHelp: true,
			examples: `ssho tunnel SOURCE[:IPv4][:tcp|udp|dns|quic] [TARGET]    TARGET defaults to local

Import TCP services on the SSH host (127.0.0.1) and print the assigned virtual IP
  ssho tunnel work

Import UDP services from a WSL distribution on Windows
  ssho tunnel Fedora7104:127.0.0.2:udp

Import a different IPv4 address reachable from work
  ssho tunnel work:192.168.1.10
  ssho tunnel work:192.168.1.10:udp
  ssho tunnel work:192.168.1.10:dns    TCP and UDP, all ports
  ssho tunnel work:192.168.1.10:quic   Low-latency UDP, all ports

Select the SSH address family for a dual-stack host
  ssho tunnel work -4
  ssho tunnel work -6

Reach the remote host's loopback service; HOST_IP is set in later local shells
  ssho shell -- 'curl http://$HOST_IP:3000'
  local app → HOST_IP:3000 → SSH → remote 127.0.0.1:3000

Reach UDP services from this client and name the task for easy cleanup
  ssho tunnel work:udp local --name games
  ssho kill games

Use the printed virtual IP on the remote Linux host to reach client TCP services
  ssho tunnel local work

Reach this client's UDP services from the remote Linux host
  ssho tunnel local:udp work
  ssho tunnel local:192.168.1.10:udp work
`,
		},
		"lsof": {
			run: runPortList, selector: cliNoSelector, group: groupPlan9, ssh: true, max: 1,
			summary: "List local or remote listening ports",
			hasHelp: true,
			examples: `List listeners on this machine
  ssho lsof

List UDP listeners on an SSH host
  ssho lsof work:udp
`,
		},
		"daemon": {
			run: runDaemonCommand, group: groupAccount, summary: "Run the account daemon",
			max:      1,
			hasHelp:  true,
			examples: "Run the account daemon in the foreground\n  ssho daemon\n",
		},
	}
	for command, spec := range cliCommands {
		for _, alias := range spec.aliases {
			commandAliases[alias] = command
		}
	}
}

func showHelp(args []string, w io.Writer) error {
	if len(args) == 0 {
		var out strings.Builder
		out.WriteString("Usage: ssho COMMAND [ARGS]\n")
		grouped := make([][]string, len(cliGroupNames))
		for command, spec := range cliCommands {
			if spec.summary != "" {
				grouped[spec.group] = append(grouped[spec.group], command)
			}
		}
		for group, names := range grouped {
			slices.Sort(names)
			fmt.Fprintf(&out, "\n%s\n", cliGroupNames[group])
			for _, name := range names {
				spec := cliCommands[name]
				label := name
				if len(spec.aliases) != 0 {
					label += " (" + strings.Join(spec.aliases, ", ") + ")"
				}
				fmt.Fprintf(&out, "  %-16s %s\n", label, spec.summary)
			}
		}
		out.WriteString("\n" + helpFooter)
		out.WriteString(`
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
		_, err := io.WriteString(w, out.String())
		return err
	}
	if len(args) != 1 {
		return usage("usage: ssho help [COMMAND]")
	}
	command := canonicalCommand(args[0])
	spec := cliCommands[command]
	if !spec.hasHelp {
		return usage("unknown help topic: %s", args[0])
	}
	return showTLDR(command, w)
}

func showTLDR(command string, w io.Writer) error {
	examples := cliCommands[canonicalCommand(command)].examples
	if examples == "" {
		return usage("no examples for %s; see ssho %s --help", command, command)
	}
	color := false
	if f, ok := w.(*os.File); ok {
		color = termui.ColorEnabled(f)
	}
	for _, line := range strings.SplitAfter(examples, "\n") {
		if strings.HasPrefix(line, "  ") {
			line = termui.Format(color, termui.Info, "%s", line)
		}
		if _, err := io.WriteString(w, line); err != nil {
			return err
		}
	}
	return nil
}

func validSession(name string) error {
	if len(name) < 1 || len(name) > 48 {
		return usage("name must contain 1–48 ASCII characters")
	}
	for i, c := range []byte(name) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || i > 0 && (c == '_' || c == '-')) {
			return usage("invalid name: use letters, digits, _ and -")
		}
	}
	return nil
}

func validOptionalSession(name string) error {
	if name == "" {
		return nil
	}
	return validSession(name)
}

func validAlias(name string) error {
	if err := validSession(name); err != nil {
		return err
	}
	if isTaskIDPrefix(name) {
		return usage("2–8 hexadecimal characters are reserved for task IDs; choose another name")
	}
	return nil
}

func validOptionalAlias(name string) error {
	if name == "" {
		return nil
	}
	return validAlias(name)
}
