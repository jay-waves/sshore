package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/shell"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/termui"
)

// Aliases resolve only command names, never operands or SSH arguments.
var commandAliases = make(map[string]string)

func canonicalCommand(name string) string {
	if command, ok := commandAliases[name]; ok {
		return command
	}
	return name
}

type cliValue uint8

const (
	cliBool cliValue = iota
	cliText
	cliDuration
	cliRetries
	cliPort
	cliPingCount
)

// Options listed by a command are switches unless they take a value here.
var cliValueOptions = map[string]cliValue{
	"--name": cliText, "-p": cliPort, "-J": cliText, "-i": cliText, "-F": cliText,
	"--io-timeout": cliDuration, "--startup-timeout": cliDuration,
	"--retries": cliRetries, "--count": cliPingCount,
}

type cliSpec struct {
	flags, aliases []string
	ssh, program   bool
	min, max       int
	selector       cliSelectorKind
	group          cliGroup
	summary        string
	help, examples string
	run            func(cliArguments) (int, error)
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
		s.ssh && slices.Contains([]string{"-p", "-J", "-i", "-F", "-v"}, name)
}

type cliArguments struct {
	command          string
	task             taskSelector
	startupDirectory string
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
	case cliRetries:
		if _, err := parseForwardRetries(value); err != nil {
			return usage("%s: %s", name, err)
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

// The literal suffix ends both sshore's options and the optional SSH block.
// Parse each block independently without starting work or reading state.
func (spec cliSpec) parse(args []string, command string) (cliArguments, error) {
	a := cliArguments{command: command, values: make(map[string]string)}
	var literalArgs, sshArgs, identityArgs []string
	var hasSSH bool
	end := slices.Index(args, "--")
	if end >= 0 {
		literalArgs, args = args[end+1:], args[:end]
	}
	if spec.ssh {
		if end := slices.Index(args, "--ssh"); end >= 0 {
			hasSSH, sshArgs, args = true, args[end+1:], args[:end]
		}
	}
	if spec.help != "" {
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
			return a, usage("use sshore %s --tldr without other arguments", command)
		}
		if arg == "--help" || arg == "-h" {
			return a, errHelp
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			a.operands = append(a.operands, arg)
			continue
		}
		name, value, attached := strings.Cut(arg, "=")
		found := spec.acceptsOption(name)
		if !found && spec.ssh {
			short, suffix, n := sshio.SplitOption([]string{arg})
			if short != "" {
				if !spec.acceptsOption(short) {
					return a, usage("SSH option %s must follow --ssh", arg)
				}
				name, value, attached, found = short, suffix, n == 1, true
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
			identityArgs = append(identityArgs, "-i", value)
			continue
		}
		a.values[name] = value
		if err := validateCLIValue(name, value, kind); err != nil {
			return a, err
		}
	}
	if spec.program {
		if end >= 0 && (len(literalArgs) == 0 || literalArgs[0] == "") {
			return a, usage("expected -- followed by an executable")
		}
		if end >= 0 && (a.has("--no-login") || a.has("--no-profile")) {
			return a, usage("--no-login and --no-profile require starting the default shell")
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
		if a.terminalMode != "" && len(a.argv) == 0 {
			return a, usage("PTY options require -- PROGRAM")
		}
		if len(a.argv) != 0 && a.terminalMode != "-t" && a.terminalMode != "-tt" {
			for _, flag := range []string{"--live-on", "--name", "--no-escape"} {
				if a.has(flag) {
					return a, usage("%s requires -t or -tt with -- PROGRAM", flag)
				}
			}
		}
	} else if command == "shell" && end >= 0 {
		return a, usage("use sshore go [HOST] -- PROGRAM [ARG...] to run a program")
	} else {
		if slices.Contains(literalArgs, "") {
			return a, usage("empty argument")
		}
		a.operands = append(a.operands, literalArgs...)
	}
	var err error
	var sshOptionsUsed sshOptionPresence
	if hasSSH {
		if len(sshArgs) == 0 {
			return a, usage("expected SSH options after --ssh")
		}
		a.ssh, sshOptionsUsed, err = parseSSHOptions(sshArgs)
		if err != nil {
			return a, err
		}
	}
	if a.has("-p") {
		if sshOptionsUsed.port {
			return a, usage("-p cannot be combined with SSH -p or -o Port after --ssh")
		}
		a.ssh = append([]string{"-p", a.values["-p"]}, a.ssh...)
	}
	if a.has("-J") {
		if sshOptionsUsed.jump {
			return a, usage("-J cannot be combined with SSH -J or -o ProxyJump after --ssh")
		}
		a.ssh = append([]string{"-J", a.values["-J"]}, a.ssh...)
	}
	if a.has("-F") {
		if sshOptionsUsed.config {
			return a, usage("-F cannot be combined with SSH -F after --ssh")
		}
		a.ssh = append([]string{"-F", a.values["-F"]}, a.ssh...)
	}
	if a.has("-v") {
		a.ssh = append([]string{"-v"}, a.ssh...)
	}
	a.ssh = append(identityArgs, a.ssh...)
	if len(a.operands) < spec.min {
		return a, usage("not enough arguments for %s; see sshore %s --help", command, command)
	}
	if spec.max >= 0 && len(a.operands) > spec.max {
		return a, usage("unexpected argument: %s", a.operands[spec.max])
	}
	switch spec.selector {
	case cliHostSelector:
		if len(a.operands) > 0 {
			if command == "lf" && a.operand(0) == "::" {
				if len(a.ssh) != 0 {
					return a, usage("lf :: uses the attached client connection")
				}
				return a, nil
			}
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
		err = usage("--breakaway requires a local program without a PTY")
	}
	return a, err
}

type sshOptionPresence struct{ port, jump, config bool }

func parseSSHOptions(suffix []string) ([]string, sshOptionPresence, error) {
	var ssh []string
	var used sshOptionPresence
	for len(suffix) > 0 {
		name, value, n := sshio.SplitOption(suffix)
		if name == "" {
			return nil, used, usage("unsupported SSH option after --ssh: %s; put sshore arguments before --ssh", suffix[0])
		}
		if n == 0 || value == "--" {
			return nil, used, usage("missing value for %s", name)
		}
		used.port = used.port || sshio.PortOption(name, value)
		used.jump = used.jump || name == "-J" || name == "-o" && sshio.ConfigKey(value) == "proxyjump"
		used.config = used.config || name == "-F"
		ssh = append(ssh, name)
		if value != "" {
			ssh = append(ssh, value)
		}
		suffix = suffix[n:]
	}
	return ssh, used, nil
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

func validateHostOperand(command, ref string) error {
	if !isBareSSHHost(ref) || strings.ContainsAny(ref, "/\\") {
		return usage("%s requires an SSH host", command)
	}
	return validSSHDestination(ref)
}

func parseStartupDestination(ref string) (taskSelector, string, error) {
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
	if path != "" && !shell.ValidStartupPath(path) {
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
	groupTask
	groupAccount
)

var cliGroupNames = [...]string{
	groupShell:   "Shells",
	groupSSH:     "SSH, files and ports",
	groupTask:    "Tasks",
	groupAccount: "Account maintenance",
}

const helpFooter = `  sshore COMMAND --help   Usage and options
  sshore COMMAND --tldr   Examples
  sshore --tldr           Quick start
  sshore --version        Release version

In a shell, Ctrl+B s opens the command console and Ctrl+B d detaches.
`

const sshOptions = `
SSH options
  -p PORT    SSH port (1–65535)
  -J HOST    Jump host
  -i FILE    Identity file (repeatable)
  -F FILE    SSH config file (-F none uses built-in defaults)
  -v         SSH diagnostics on stderr

Put extra SSH options after --ssh, for example --ssh -o ConnectTimeout=5.
This also accepts -l, -c, -m, -4, -6, -vv and -vvv.
Specify the port, jump host and config file only once across both option blocks.
Use a terminal for host key prompts and interactive authentication.
Use sshore forward for ports. SSH forwarding rules are ignored.
The SSH client rejects ProxyCommand, SSH compression, IdentityAgent,
PKCS11Provider, and agent or X11 forwarding.
`

const connectionOptions = `  --no-escape    Disable Ctrl+B shortcuts
`

const startupLocationHelp = `Use HOST for an SSH host, or omit DESTINATION or use : for this machine.
Set the startup directory with HOST:PATH or :PATH. PATH must be absolute or
start with ./ or ../. Quote paths with spaces.
Use a local directory under a running SSHore mount followed by a colon, such
as ~/pi/src:, to use the mount's saved SSH route and remote directory.
Inside a mount, .: selects the current directory on its SSH host.
Use ./NAME: for a mounted directory named NAME in the current directory.
`

const shellStartupOptions = `
Terminal options
  --name NAME    Name the session
  --live-on      Keep it running after disconnect or parent exit
                 Reconnect automatically from an interactive SSH terminal
  --no-login     Start a non-login shell (Linux and macOS)
  --no-profile   Skip optional startup files (implies --no-login on Linux and macOS)
` + connectionOptions

const shellConnectionHelp = `
Managed SSH sessions use the same SSHore release on both ends.
` + sshOptions

const connectionFlags = "--no-escape"
const terminalStartupFlags = connectionFlags + " --name --live-on --no-login --no-profile"

var cliCommands map[string]cliSpec

func init() {
	cliCommands = map[string]cliSpec{
		"": {
			flags: []string{"--version"},
			examples: `Open a remote shell
  sshore shell work

Resume a detached task shown by sshore list
  sshore attach 7afe22

Upload a file
  sshore copy report.txt work:/tmp/

Reach a remote service on local port 8080
  sshore forward work:3000 8080

Run sshore COMMAND --tldr for more examples.
`,
		},
		"keygen": {
			run: runKeygen, group: groupSSH, summary: "Generate an Ed25519 SSH key pair",
			max: 1,
			help: `Usage: sshore keygen [PATH]

Create an OpenSSH Ed25519 key pair at PATH and PATH.pub.
The default private key is ~/.ssh/id_ed25519. Existing files are kept.
Press Enter at the passphrase prompt to leave the key unencrypted.
`,
			examples: `Create an SSH key at the default path
  sshore keygen

Create a key at a separate path
  sshore keygen ~/.ssh/work_ed25519
`,
		},
		"copy-id": {
			run: runCopyID, selector: cliHostSelector, group: groupSSH, summary: "Install an SSH public key on a host",
			ssh: true, min: 1, max: 1, flags: []string{"--windows-admins"},
			help: `Usage: sshore copy-id HOST [--windows-admins] [SSH options]

Install a public key from the host's IdentityFile settings into the remote
account's ~/.ssh/authorized_keys. If several keys are available, choose one.
On Windows, --windows-admins writes to the shared administrators_authorized_keys
file. The default sshd configuration uses it for administrator accounts.
` + sshOptions,
			examples: "Install a configured public key on an SSH host\n  sshore copy-id work\n",
		},
		"install": {
			run: runInstall, group: groupAccount, summary: "Install the local sshore client",
			max: 1, flags: []string{"--apply"},
			help: `Usage: sshore install [:|:PATH]

Install the latest client release from outside a managed shell.
Omit PATH for the default location or use :PATH with an absolute executable path.
The installer preserves settings and history and asks before ending running tasks.
`,
			examples: "Install the latest client release\n  sshore install\n",
		},
		"ping": {
			run: runPing, selector: cliHostSelector, group: groupSSH, summary: "Measure SSH connection time and latency",
			ssh: true, min: 1, max: 1, flags: []string{"--count"},
			help: `Usage: sshore ping HOST [--count N] [SSH options]

Report SSH connection time and the min, average and max round-trip time of
keepalive probes. Probes run in groups of up to 10, one second apart.
--count N sets the total number of probes (1–1000, default 30).
` + sshOptions,
			examples: "Measure latency to an SSH host\n  sshore ping work --count 20\n",
		},
		"shell": {
			run: runShell, selector: cliStartupSelector, group: groupShell, summary: "Open a managed shell", aliases: []string{"sh"},
			ssh: true, max: 1, flags: strings.Fields(terminalStartupFlags),
			help: `Usage: sshore shell [DESTINATION] [terminal options] [SSH options]

Open a managed shell. A shell ends when its connection or parent ends unless
you detach it or start it with --live-on.

` + startupLocationHelp + shellStartupOptions + shellConnectionHelp,
			examples: `Open a local shell
  sshore shell

Name a remote shell and keep it running across disconnects
  sshore shell work --name build --live-on
`,
		},
		"start": {
			run: runShell, selector: cliStartupSelector, group: groupShell, summary: "Run a program or open the launch review", aliases: []string{"go"},
			ssh: true, program: true, max: 1, flags: strings.Fields(terminalStartupFlags + " -t -tt -T --breakaway"),
			help: `Usage: sshore start [DESTINATION] [terminal options] [SSH options]
       sshore start [DESTINATION] [options] -- PROGRAM [ARG...]

Omit PROGRAM to review the launch. Enter starts the shell, e edits the command
and Esc cancels.
An explicit PROGRAM gets its arguments directly. Pass a shell for shell syntax.

Program terminal modes
  -t     Allocate a managed PTY when stdin is a terminal
  -tt    Allocate a managed PTY even with redirected stdin
  -T     Use separate streams without a PTY (default)
  --breakaway  Run locally outside the current task, with no stdin

With PROGRAM, --name, --live-on and --no-escape require a PTY.
--no-login and --no-profile apply only to the default shell.

` + startupLocationHelp + shellStartupOptions + shellConnectionHelp,
			examples: `Run a program on an SSH host
  sshore start work -- make -j4

Build on the SSH host from inside a mounted project
  cd ~/pi/src
  sshore go .: -- make

Run a command through the remote shell
  sshore start work -- sh -c 'make && make test'

Keep a remote editor running across disconnects
  sshore start work:/srv/project -t --live-on -- nvim .
`,
		},
		"attach": {
			run: runTargetCommand, selector: cliAttachSelector, group: groupShell, summary: "Resume a detached session", aliases: []string{"a"},
			ssh: true, max: 1, flags: strings.Fields(connectionFlags),
			help: `Usage: sshore attach [ID|NAME|HOST] [--no-escape] [SSH options]

Resume the latest eligible local session with no operand. A name matches a
known session first, then an SSH host's latest detached session. Use an ID
when a name is ambiguous.

Terminal options
` + connectionOptions + shellConnectionHelp,
			examples: `Resume the latest eligible local session
  sshore attach

Resume a detached session by ID
  sshore attach 7afe22
`,
		},
		"detach": {
			run: runDetach, group: groupShell, summary: "Pin and leave the current shell", aliases: []string{"d"},
			max: 1,
			help: `Usage: sshore detach [DURATION]

Leave the current shell running and return to its parent or the command prompt.
Omit DURATION to keep it indefinitely, or set a limit such as 2h.
Ctrl+B d detaches with no limit. Use sshore attach to resume.
`,
			examples: "Detach and keep the shell for two hours\n  sshore detach 2h\n",
		},
		"pstree": {
			run: runPstree, group: groupTask, summary: "Show the task tree", aliases: []string{"ps"},
			help: `Usage: sshore pstree

Show tasks grouped by host, with child shells beneath their parents.
A * after the ID marks the current shell.

` + inventoryStateHelp,
			examples: "See which shells belong to each host and parent\n  sshore pstree\n",
		},
		"list": {
			run: runList, group: groupTask, summary: "Show task details", aliases: []string{"ls"},
			help: `Usage: sshore list

List session, mount and forward IDs. PARENT is the parent shell's ID.
A * after an ID marks the current shell. A forward's arrow goes from the
service to the listening endpoint.

` + inventoryStateHelp,
			examples: "Find a task ID for attach or kill\n  sshore list\n",
		},
		"kill": {
			run: runTargetCommand, selector: cliKillSelector, group: groupTask, summary: "End tasks or shut down the account daemon",
			ssh: true, max: -1, flags: []string{"--all", "--reset"},
			help: `Usage: sshore kill ID|NAME [ID|NAME ...] [SSH options]
       sshore kill [HOST] --all [--reset] [SSH options]

Stop tasks by ID or unambiguous name. Use one account for a batch.
SSHore checks every target before stopping any and reports stop failures together.
Stop resources listed under origin from the account that owns them.

Effects
  Shell     Ends the shell and its managed processes immediately. Save work first.
  Mount     Unmounts first. A busy mount stays active for retry.
  Forward   Closes the forward and its active connections.

Explicit task targets stop without confirmation. --all asks before ending tasks
and stopping the local daemon.
With HOST, it stops this client's daemon on that host and the local resources
connected to it.

--reset also clears local state and caches. With HOST, it reviews every release
deployed by this client on that host, then stops tasks and removes server files
and state after one confirmation. A release that fails to stop is kept.
Reset always asks for confirmation.
Run a local reset outside managed shells.
` + sshOptions,
			examples: `Stop a task by ID from sshore list
  sshore kill 7afe22

Stop the local account daemon
  sshore kill --all
`,
		},
		"copy": {
			run: runCopy, group: groupSSH, summary: "Copy files locally or over SSH", aliases: []string{"cp"},
			ssh: true, min: 2, max: -1, flags: []string{"-r", "--checksum"},
			help: `Usage: sshore copy [-r [--checksum]] SOURCE... TARGET [SSH options]

A bare path or :PATH selects this machine. HOST:PATH selects an SSH host.
For an upload, TARGET can also be a path in a writable SSHore mount.
Use the same HOST on both ends to copy on the SSH host itself.
Copies between different SSH hosts are unsupported. Bracket IPv6 addresses in HOST:PATH.
An empty path uses the current directory on this machine or the SSH host's home.
From an attached shell, ::[PATH] requests the attached client's approval.

Copy up to 16 sources from one machine. Multiple sources need a destination directory.
Same-machine copies use the system copy command and keep existing files.
For a transfer, use - for stdin or stdout with one explicit file on an SSH host.
A failed transfer can leave partial data on stdout.

  -r           Copy directories, including empty ones
  --checksum   During a recursive transfer, compare equal-size files by SHA-256

Without --checksum, recursive transfers skip files with matching size and
modification time to the second. Transfers keep conflicts, report them after
copying other files and reject symlinks.
Use src/ or src/. to copy just its contents.
` + sshOptions,
			examples: `Copy a local file
  sshore copy report.txt report.bak

Copy within one SSH host
  sshore copy work:/data/report.txt work:/backup/

Upload a file
  sshore copy report.txt work:/tmp/

Upload through an active mount
  sshore copy report.txt ~/pi/src/

Download a file
  sshore copy work:/tmp/report.txt ./report.txt

Copy the contents of a directory
  sshore copy -r ./project/ work:/srv/project/

Stream a remote file to stdout
  sshore copy work:/tmp/report.txt -

Ask the attached client to receive a file
  sshore copy report.txt ::
`,
		},
		"mount": {
			run: runMount, group: groupSSH, summary: "Mount a remote directory", aliases: []string{"mnt"},
			ssh: true, min: 2, max: 2, flags: strings.Fields("--read-only --io-timeout --startup-timeout --stats --live-on"),
			help: `Usage: sshore mount HOST:SOURCE :[MOUNTPOINT] [options] [SSH options]
       sshore mount LOCAL HOST:[MOUNTPOINT] [options] [SSH options]
       sshore mount :[DIRECTORY] ::[MOUNTPOINT] [--read-only]

Mount a directory in the background. Use sshore kill ID to unmount.
HOST: and HOST:~ select the remote home. Use HOST:E:/project for a Windows drive.
Omit the path after the mountpoint colon to use ~/mnt/NAME on Linux or macOS,
or a free drive letter on Windows. A custom mountpoint must be an existing empty directory on
Linux or macOS, or a free drive letter or nonexistent directory on Windows.

Needs FUSE on Linux, WinFsp on Windows, or macFUSE with its kernel extension
on Apple Silicon (experimental).

Options
  --read-only                  Reject changes through the mount
  --io-timeout DURATION        SFTP queue, request and handshake limit (default 60s)
  --startup-timeout DURATION   Startup limit, including authentication (default 0s)
  --stats                      Report request and cache statistics
  --live-on                    Keep the client mountpoint and reconnect on access (experimental)

Use 0s to disable a time limit. An in-flight SFTP timeout closes the connection.
With --live-on, kill disconnects the mount. A later access reconnects without prompts.
From an attached shell, :: asks the client to approve and pick the mountpoint.
` + sshOptions,
			examples: `Mount the remote home at an automatic mountpoint
  sshore mount work: :

Mount a directory read-only
  sshore mount work:/srv/project : --read-only

Mount the current directory on the SSH host
  sshore mount . work:

Request a mount on the attached client
  sshore mount :/srv/project :: --read-only
`,
		},
		"lf": {
			run: runFileBrowser, selector: cliHostSelector, group: groupSSH, ssh: true, max: 1,
			summary: "Browse local or SSH directories",
			help: `Usage: sshore lf [HOST|::] [SSH options]

Without a host, browse the current directory on the machine running lf.
With HOST, start in that host's home. From an attached SSH shell, :: starts
on the attached client. Tab switches machines only with HOST or ::.

Keys
  hjkl            Navigate (l opens a directory or archive)
  /               Search file names in the current directory
  r, s            Refresh or change sort order
  e, i, o         Edit, page or open files on the machine running the browser
  q               Print the selected machine's absolute path to stdout
  Ctrl+C          Cancel

From inside an archive, q returns the directory
containing it. Use cd when the path is on the same machine as your shell.
` + sshOptions,
			examples: `Browse an SSH host
  sshore lf work

Choose a directory and change to it in a POSIX shell
  dir=$(sshore lf) && cd -- "$dir"
`,
		},
		"lp": {
			run: runPortList, selector: cliHostSelector, group: groupSSH, ssh: true, max: 1,
			flags: []string{"--udp"}, summary: "List listening ports",
			help: `Usage: sshore lp [HOST] [--udp] [SSH options]

Print TCP listeners on 127.0.0.1 or 0.0.0.0, sorted by port.
Omit HOST to inspect this machine. A dash means the PID or process name
could not be resolved. Use sshore forward to expose a port.

  --udp          Include UDP listeners
` + sshOptions,
			examples: `List listeners on this machine
  sshore lp

List TCP and UDP listeners on an SSH host
  sshore lp work --udp
`,
		},
		"forward": {
			run: runEndpointForward, group: groupSSH, summary: "Forward TCP or UDP ports", aliases: []string{"fwd"},
			ssh: true, min: 2, max: maxRequestItems + 1, flags: []string{"--retries", "--udp"},
			help: `Usage: sshore forward SOURCE... TARGET [--udp] [--retries N] [SSH options]

Listen on TARGET and send traffic to SOURCE. A bare port or :PORT selects this
machine. HOST:PORT selects an SSH host. In an attached shell, :: selects the
attached client and requests its approval.

Omit the client-side port to reuse the service's port. A batch takes up to 16
distinct source ports on one machine and a target without a port. Each mapping
gets its own task ID. Successful mappings stay active if another fails.
Use sshore kill ID to stop one.

  --udp          Forward UDP (default TCP)
  --retries N    Reconnect after SSH loss (0–10, default 0)

Retries require noninteractive SSH authentication. Open connections close on
disconnect. Requests from an attached shell inherit its SSH settings.
` + sshOptions,
			examples: `Reach a remote service on local port 8080
  sshore forward work:3000 8080

Reach a local service on the SSH host's port 8080
  sshore forward 3000 work:8080

Mirror two remote ports locally
  sshore forward work:3000 work:3001 :

Forward a remote DNS service to local UDP port 1053
  sshore forward --udp work:53 1053
`,
		},
		"daemon": {
			run: runDaemonCommand, group: groupAccount, summary: "Run the account daemon",
			max: 1,
			help: `Usage: sshore daemon [mount|forward]

Run the account daemon in the foreground. SSHore normally starts it on demand.
It exits after 30 seconds without tasks or connections.
The daemon uses mount and forward to start its workers.
`,
			examples: "Run the account daemon in the foreground\n  sshore daemon\n",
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
		out.WriteString("Usage: sshore COMMAND [ARGS]\n")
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
		_, err := io.WriteString(w, out.String())
		return err
	}
	if len(args) != 1 {
		return usage("usage: sshore help [COMMAND]")
	}
	spec := cliCommands[canonicalCommand(args[0])]
	if spec.help == "" {
		return usage("unknown help topic: %s", args[0])
	}
	first, rest, _ := strings.Cut(spec.help, "\n\n")
	h := first + "\n\n"
	if len(spec.aliases) != 0 {
		h += "Also available as " + strings.Join(spec.aliases, ", ") + ".\n\n"
	}
	_, err := io.WriteString(w, h+rest)
	return err
}

func showTLDR(command string, w io.Writer) error {
	examples := cliCommands[canonicalCommand(command)].examples
	if examples == "" {
		return usage("no examples for %s; see sshore %s --help", command, command)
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

func validAlias(name string) error {
	if err := validSession(name); err != nil {
		return err
	}
	if isTaskIDPrefix(name) {
		return usage("2–8 hexadecimal characters are reserved for task IDs; choose another name")
	}
	return nil
}
