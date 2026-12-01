package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"sort"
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

type cliOption struct {
	kind  cliValue
	alias string
}

// Canonical option definitions own the public command grammar.
var cliOptions = map[string]cliOption{
	"-t":          {},
	"-tt":         {},
	"-T":          {},
	"--udp":       {},
	"-r":          {},
	"--name":      {kind: cliText},
	"--apply":     {},
	"--port":      {kind: cliPort, alias: "-p"},
	"--verbose":   {alias: "-v"},
	"-J":          {kind: cliText},
	"-i":          {kind: cliText},
	"-F":          {kind: cliText},
	"--no-escape": {}, "--live-on": {}, "--no-login": {}, "--no-profile": {},
	"--all":            {},
	"--windows-admins": {},
	"--reset":          {},
	"--read-only":      {}, "--stats": {}, "--direct-io": {}, "--compress": {}, "--no-compress": {},
	"--io-timeout": {kind: cliDuration}, "--startup-timeout": {kind: cliDuration},
	"--retries": {kind: cliRetries},
	"--count":   {kind: cliPingCount},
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

func (s cliSpec) option(name string) (string, cliOption, bool) {
	if s.ssh {
		for _, canonical := range [...]string{"--port", "-J", "-i", "-F", "--verbose"} {
			option := cliOptions[canonical]
			if name == canonical || name == option.alias {
				return canonical, option, true
			}
		}
	}
	if slices.Contains(s.flags, name) {
		return name, cliOptions[name], true
	}
	return "", cliOption{}, false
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

func validateCLIValue(name, value string, option cliOption) error {
	switch option.kind {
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
	if name == "--direct-io" && runtime.GOOS != "linux" {
		return usage("--direct-io is supported only on Linux")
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
		canonical, option, found := spec.option(name)
		if !found && spec.ssh {
			short, suffix, n := sshio.SplitOption([]string{arg})
			switch short {
			case "-J", "-p", "-i", "-F":
				if n == 1 {
					name, value, attached = short, suffix, true
					canonical, option, found = spec.option(name)
				}
			case "":
			default:
				return a, usage("SSH option %s must follow --ssh", arg)
			}
		}
		if !found {
			return a, usage("unsupported option: %s", name)
		}
		if a.has(canonical) {
			return a, usage("%s may only be specified once", canonical)
		}
		if option.kind != cliBool {
			if !attached {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "--") ||
					(name == "-J" || name == "-p" || name == "-i" || name == "-F") && strings.HasPrefix(args[i], "-") {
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
		if canonical == "-i" {
			identityArgs = append(identityArgs, "-i", value)
			continue
		}
		a.values[canonical] = value
		if err := validateCLIValue(canonical, value, option); err != nil {
			return a, err
		}
	}
	if a.has("--compress") && a.has("--no-compress") {
		return a, usage("--compress and --no-compress are mutually exclusive")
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
	if a.has("--port") {
		if sshOptionsUsed.port {
			return a, usage("--port cannot be combined with SSH -p or -o Port")
		}
		a.ssh = append([]string{"-p", a.values["--port"]}, a.ssh...)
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
	if a.has("--verbose") {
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
	host, path, err := splitEndpoint(ref)
	if err != nil {
		return taskSelector{}, "", err
	}
	target, err := scopedTaskAccount(host)
	if err != nil {
		return taskSelector{}, "", err
	}
	if path != "" && !shell.ValidStartupPath(path) {
		return taskSelector{}, "", usage("invalid startup path %q; use an absolute path, ./ or ../; use --name for a task name", path)
	}
	return target, path, nil
}

func taskIDOperand(ref string) string {
	if id, ok := strings.CutPrefix(ref, "task:"); ok && validTaskUID(id) {
		return id
	}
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

func scopedTaskAccount(host string) (taskSelector, error) {
	switch host {
	case "here":
		return taskSelector{}, nil
	case "origin":
		return taskSelector{}, usage("select : or an SSH host")
	}
	return taskSelector{scope: taskSSH, host: host}, nil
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

const helpFooter = `Start: sshore shell work  Resume: sshore attach 7afe22
In a session: Ctrl+B c opens a nested shell; d pins and detaches; r redraws.
Ctrl+B a attaches the latest eligible session; s or : opens the command prompt.
Examples: sshore --tldr             Details: sshore COMMAND --help
Version: sshore --version
Endpoints: : selects this machine; :: selects the attached client.
Use brackets around IPv6 hosts in endpoints.
`

const sshOptions = `
-p PORT (alias: --port) selects the SSH port (1–65535).
-J DEST selects a jump host. -i FILE adds a private key file and may be repeated.
-F FILE selects an SSH configuration file. -F none uses built-in defaults.
-v (alias: --verbose) prints SSH connection, authentication and negotiation details to stderr.
Other SSH options follow --ssh.
Do not repeat a top-level port, jump host or configuration file after --ssh.
Configuration options: -p -i -J -F -l -o -c -m -v/-vv/-vvv -4 -6.
An interactive terminal is required for passphrases, passwords and
keyboard-interactive login.
Forwarding rules in SSH config and -L, -R, -D produce a warning and are ignored.
Use sshore forward for port forwarding. Compression, agent/X11 forwarding and
ProxyCommand are unsupported.
`

const connectionOptions = `  --no-escape           Disable Ctrl+B shortcuts
  --no-compress         Send remote output verbatim
`

const startupLocationHelp = `HOST and HOST: use the host's default startup directory. Use : for
the local default. To select a directory, use HOST:PATH or :PATH.
PATH must be absolute or start with ./ or ../. Quote paths that contain spaces.

  --name NAME           Set a name for the new session
`

const shellStartupOptions = `  --live-on             Keep running after disconnect or parent exit
  --no-login            Use non-login startup (Linux and macOS)
  --no-profile          Skip optional shell startup files; implies --no-login on Linux and macOS
`

const shellConnectionHelp = `
Managed connections deploy the matching server through SSH and SFTP.
` + sshOptions

const connectionFlags = "--no-escape --no-compress"
const terminalStartupFlags = connectionFlags + " --name --live-on --no-login --no-profile"

var cliCommands map[string]cliSpec

func init() {
	cliCommands = map[string]cliSpec{
		"": {
			flags: []string{"--version"},
			examples: `Start a temporary remote shell
  sshore shell work
Resume it after detaching with Ctrl+B d
  sshore attach 7afe22
Upload a file
  sshore copy ./report.txt work:/tmp/report.txt
Mirror a remote service on a local port
  sshore forward work:3000 8080

More examples: sshore shell|copy|mount|forward --tldr
`,
		},
		"keygen": {
			run: runKeygen, group: groupSSH, summary: "Generate an Ed25519 SSH key pair",
			max: 1,
			help: `Usage: sshore keygen [PATH]

Generate an OpenSSH Ed25519 key pair. The default private key path is
~/.ssh/id_ed25519. The public key uses the same path with a .pub suffix.
Existing files are kept. Press Enter at the passphrase prompt for no passphrase.
`,
		},
		"copy-id": {
			run: runCopyID, selector: cliHostSelector, group: groupSSH, summary: "Install an SSH public key on a host",
			ssh: true, min: 1, max: 1, flags: []string{"--windows-admins"},
			help: `Usage: sshore copy-id HOST [--windows-admins] [--ssh SSH_OPTIONS...]

Install a public key from the host's effective IdentityFile settings into
the remote account's ~/.ssh/authorized_keys. If several keys are available,
choose one in the terminal with Tab completion.
On Windows, --windows-admins installs into the shared administrators_authorized_keys
file, authorizing the key for administrator accounts under the default sshd configuration.
` + sshOptions,
			examples: "Install the configured public key\n  sshore copy-id work\n",
		},
		"install": {
			run: runInstall, group: groupAccount, summary: "Install the local sshore client",
			max: 1, flags: []string{"--apply"},
			help: `Usage: sshore install [:[PATH]]

Install the latest client release. Review running tasks before replacement.
Installation preserves settings and history. Use kill --all --reset to clear state.
Run outside managed shells. Use :PATH to specify an absolute executable path.
`,
			examples: "Install the latest client release\n  sshore install\n",
		},
		"ping": {
			run: runPing, selector: cliHostSelector, group: groupSSH, summary: "Measure SSH connection and round-trip latency",
			ssh: true, min: 1, max: 1, flags: []string{"--count"},
			help: `Usage: sshore ping HOST [--count N] [--port PORT] [--ssh SSH_OPTIONS...]

Measure authenticated SSH connection time and round-trip latency. Each sample
times a keepalive request and its reply on the same SSH connection.
--count accepts 1 to 1000 total samples (default 30). Each group has up to
10 samples. Groups are 1 second apart. Probes have a 30s budget, excluding
the intervals.
` + sshOptions,
			examples: "Measure latency to an SSH host\n  sshore ping work --count 20\n",
		},
		"shell": {
			run: runShell, selector: cliStartupSelector, group: groupShell, summary: "Open a managed shell", aliases: []string{"sh"},
			ssh: true, max: 1, flags: strings.Fields(terminalStartupFlags),
			help: `Usage: sshore shell [HOST[:[PATH]]] [--name NAME] [options] [--ssh SSH_OPTIONS...]

Alias: sh

Start a shell on this machine or an SSH host. A shell ends with its starting
connection or parent shell unless started with --live-on or explicitly detached.
Opening a shell from an interactive session creates a child. Its parent waits for it to return.

` + startupLocationHelp + shellStartupOptions + connectionOptions + shellConnectionHelp,
			examples: "Open a remote shell\n  sshore sh work --name build\nOpen a local shell\n  sshore sh --name build\n",
		},
		"start": {
			run: runShell, selector: cliStartupSelector, group: groupShell, summary: "Run a program or open the launch review", aliases: []string{"go"},
			ssh: true, program: true, max: 1, flags: strings.Fields(terminalStartupFlags + " -t -tt -T"),
			help: `Usage: sshore start [HOST[:[PATH]]] [--name NAME] [options] [-t | -tt | -T] [--ssh SSH_OPTIONS...] [-- PROGRAM [ARG...]]

Alias: go

With -- PROGRAM, execute directly with separate standard streams and no PTY.
Each argument is passed to PROGRAM. To use shell syntax, pass a shell explicitly.

  -t     Use a managed PTY if standard input is a terminal
  -tt    Use a managed PTY even with redirected standard input
  -T     Disable PTY allocation (the default for explicit programs)

--live-on, --name and --no-escape apply to managed terminals. A managed task ends
with its starting connection or parent unless pinned or explicitly detached.

Omit -- PROGRAM to open the full-screen launch review. Press Enter to start
the default shell, e to edit the command line, or Esc to cancel.
Inside a managed session, the command returns the result of handing off the
terminal. Control returns to the parent terminal when the child ends or detaches.

` + startupLocationHelp + shellStartupOptions + connectionOptions + shellConnectionHelp,
			examples: "Run a program without a PTY\n  sshore go work -- make -j4\nUse shell syntax\n  sshore go work -- sh -c 'make && make test'\nKeep an editor running after disconnect\n  sshore go -t work:/srv/project --name editor --live-on -- nvim .\n",
		},
		"attach": {
			run: runTargetCommand, selector: cliAttachSelector, group: groupShell, summary: "Resume a detached session", aliases: []string{"a"},
			ssh: true, max: 1, flags: strings.Fields(connectionFlags),
			help: `Usage: sshore attach [ID|NAME|HOST] [options] [--ssh SSH_OPTIONS...]

With no operand, resume the most recently detached eligible local session.
An ID selects a task. Other operands match a known session name first, then
the most recently detached eligible session on that SSH host. If a name is
ambiguous, use an ID.

Options:
` + connectionOptions + shellConnectionHelp,
		},
		"detach": {
			run: runDetach, group: groupShell, summary: "Pin and leave the current shell", aliases: []string{"d"},
			max: 1,
			help: `Usage: sshore detach [DURATION]

Pin the current shell and return to its parent or the root prompt.
Detach keeps its parent edge. Omit DURATION to keep the shell until it exits.
Use attach to resume it. Ctrl+B d also pins and detaches.
`,
		},
		"pstree": {
			run: runPstree, group: groupTask, summary: "Show the task tree", aliases: []string{"ps"},
			help: `Usage: sshore pstree  (alias: ps)

Show tasks under their host roots, with type/ID labels and terminal parent edges.
A * after the ID marks the current shell. Use list for details.

` + inventoryStateHelp,
		},
		"list": {
			run: runList, group: groupTask, summary: "Show task details", aliases: []string{"ls"},
			help: `Usage: sshore list  (alias: ls)

List terminal sessions, mounts and forwards, including read-only resources under origin.
A * after the ID marks the current shell.
PARENT shows the parent session's short ID. For a terminal, DETAIL starts with
the executable name. A forward's arrow points from the service to the machine listening on its behalf.

` + inventoryStateHelp,
		},
		"kill": {
			run: runTargetCommand, selector: cliKillSelector, group: groupTask, summary: "End tasks or shut down the account daemon",
			ssh: true, max: -1, flags: []string{"--all", "--reset"},
			help: `Usage: sshore kill ID|NAME [ID|NAME ...] [--ssh SSH_OPTIONS...]
       sshore kill [HOST] --all [--reset] [--ssh SSH_OPTIONS...]

Select a known shell, mount or forward by its ID or name. An ambiguous name
requires an ID. Batch targets must use the same account daemon. Every target is
checked before stopping begins. Duplicate targets and tasks that exit during
the batch are skipped. Stops are attempted in order and failures are reported
afterward with a nonzero exit status. Stop resources listed under origin on
the account that owns them.

Effects:
  Shell     Kills the shell and its identified processes without confirmation.
            Unsaved work may be lost.
  Mount     Unmounts first; a busy mount stays active for retry.
  Forward   Closes the forward and its active connections.

--all stops the local daemon when HOST is omitted. With HOST it stops this
client's matching remote daemon and local resources connected to HOST.
It shows running tasks before shutdown. Answer y to end them.

--reset also clears local sshore state and caches when HOST is omitted. With
HOST it removes this client's current remote server and its state. Reset always
requires confirmation. Run local reset outside managed shells.
` + sshOptions,
		},
		"copy": {
			run: runCopy, group: groupSSH, summary: "Copy files over SSH", aliases: []string{"cp"},
			ssh: true, min: 2, max: -1, flags: []string{"-r", "--no-compress"},
			help: `Usage: sshore copy [-r] [--no-compress] SOURCE... TARGET [--ssh SSH_OPTIONS...]

Alias: cp

A bare path belongs to the machine running this command. Use HOST:PATH
for an SSH host. Use : for an explicit local endpoint.
In an attached remote shell, :: selects the attached client and requests its approval.
An empty local path uses the current directory and an empty SSH path uses the
remote home. An empty source selects a directory and requires -r. Use - for standard input or output
with an explicit file.
Remote copies use Snappy framing by default. Use --no-compress to send plain SFTP.
Copy accepts up to 16 source arguments. Multiple sources require a destination directory.
Use -r to copy directories over SSH, including empty directories. Recursive
copy rejects symbolic links and does not overwrite existing files.
Recursive copy requires filesystem paths. With ::, approval is per directory.

  sshore copy report.zip work:/tmp/
  sshore cp -r ./project work:/tmp/
  sshore cp -r : work:
  sshore copy work:/tmp/report.txt -
  sshore copy - work:/tmp/report.txt

A failure stops the batch and keeps completed files. Stdout may already
contain partial data. The remote sshore release must match exactly.
` + sshOptions,
			examples: `Upload a file
  sshore copy ./report.txt work:/tmp/report.txt
Download a file
  sshore copy work:/tmp/report.txt ./report.txt
Use a different SSH port
  sshore copy ./report.txt work:/tmp/report.txt --port 2222
`,
		},
		"mount": {
			run: runMount, group: groupSSH, summary: "Mount a remote directory", aliases: []string{"mnt"},
			ssh: true, min: 2, max: 2, flags: strings.Fields("--read-only --io-timeout --startup-timeout --stats --direct-io --compress --no-compress"),
			help: `Usage: sshore mount HOST:SOURCE MOUNTPOINT [options] [--ssh SSH_OPTIONS...]
       sshore mount :[DIRECTORY] ::[MOUNTPOINT] [--read-only]

Mount a remote directory over SFTP. The client deploys and starts a remote
helper with the same release version.
On a Windows host, use a drive-letter path such as HOST:E:/project.
Mounts run in the background. Use sshore kill TASK to unmount.
HOST: and HOST:~ mount the remote home.
Use [HOST]:SOURCE for an IPv6 address.
Pass : to allocate a mountpoint automatically. Linux and macOS use
~/mnt/NAME. Windows selects a free drive letter.
Requires FUSE on Linux, WinFsp on Windows, or macFUSE with its kernel extension
on Apple Silicon Macs (experimental).
A custom mountpoint must be an existing empty directory on Linux or macOS, or a
free drive letter or nonexistent directory on Windows.

Options:
  --read-only                  Reject changes through the mount
  --io-timeout DURATION        SFTP queue, request and handshake timeouts (60s; 0s disables)
  --startup-timeout DURATION   Startup including authentication (0s disables)
  --stats                      Report request and cache statistics
  --compress                   Use Snappy on the SFTP data stream (default)
  --no-compress                Send plain SFTP
  --direct-io                  Disable kernel read caching (Linux)

From an attached remote shell, :: selects the attached client.
Approve the request on the attached client and choose a mountpoint.
If the filesystem reports a busy mount, close files and retry sshore kill TASK.
In-flight request timeouts close the whole mount connection;
affected writes are not retried.

Example: sshore mount work:/srv/project : --read-only
` + sshOptions,
			examples: `Mount a remote directory at the default local mountpoint
  sshore mount work:/srv/project :
Mount read-only
  sshore mount work:/srv/project : --read-only

Requires FUSE on Linux, WinFsp on Windows, or macFUSE with its kernel extension
on Apple Silicon Macs (experimental).
`,
		},
		"lf": {
			run: runFileBrowser, selector: cliHostSelector, group: groupSSH, ssh: true, max: 1, flags: []string{"--no-compress"},
			summary:  "Browse files locally or on an SSH host",
			help:     "Usage: sshore lf [HOST] [--no-compress] [options]\n\nUse --no-compress for plain file transfers and mounts.\nSpace toggles a mark and moves down. Esc clears marks. Press p in the destination to paste.\nWith a host, Tab switches machines. Mark one directory and press m inside\nthe directory on the opposite machine to mount the remote directory locally.\n:pwd shows the current directory path. Press y to copy it. :mkdir NAME creates a directory here.\n:mv SOURCE DEST renames an entry here. Quote names with spaces for mv. mkdir also accepts a quoted name.\nTab completes names in mv and mkdir. r refreshes the directory. s toggles name/time sorting. w or $ opens a shell and q quits.\nUse l to enter directories or archives, o to open with the system, e for EDITOR and i for PAGER.\n" + sshOptions,
			examples: "Browse this machine\n  sshore lf\nBrowse an SSH host and switch to this machine with Tab\n  sshore lf work\n",
		},
		"lp": {
			run: runPortBrowser, selector: cliHostSelector, group: groupSSH, ssh: true, max: 1,
			summary:  "Browse TCP and UDP ports and forward selected services",
			help:     "Usage: sshore lp [HOST] [options]\n\nBrowse TCP listeners by default. Press u for UDP or t for TCP.\nThe header shows whether the browsing account is running as administrator.\nUse / to filter (Enter applies, Esc cancels, Ctrl+U clears the input).\nUse r to refresh, s to switch port/process sort, and y to copy the address.\nWhen two machines are available, mark ports with Space, switch machines with Tab,\nand press f at the destination. Esc clears marks first, then the filter. Choose a target port for one service,\nor mirror up to 16 ports of the same protocol at their original numbers.\nIn an attached shell, run sshore lp to browse the current machine and the attached client.\nTab switches between them. The client approves the selected forwards. q quits.\n" + sshOptions,
			examples: "Browse ports on this machine\n  sshore lp\nStart on an SSH host and switch machines with Tab\n  sshore lp work\n",
		},
		"forward": {
			run: runEndpointForward, group: groupSSH, summary: "Forward TCP or UDP ports", aliases: []string{"fwd"},
			ssh: true, min: 2, max: maxRequestItems + 1, flags: []string{"--retries", "--udp"},
			help: `Usage: sshore forward SOURCE... TARGET [options] [--ssh SSH_OPTIONS...]

Mirror the service at SOURCE on TARGET. Use a bare port for the current machine
and HOST:PORT for an SSH host. Use : to use the same port on the local machine.
Use :: for the attached client from an attached remote shell.
With multiple sources, specify up to 16 distinct ports on the same machine.
Use a target without a port to mirror each source port, for example:
  sshore forward work:3000 work:3001 :
  sshore forward 3000 3001 ::
The attached client approves the batch together. Each mapping has its own task ID.
Every mapping is attempted. Successful forwards stay running and failures are reported together.
The account daemon manages the forward. Use sshore kill ID to stop it.

  sshore forward work:3000 8080
  sshore forward 8080 work:3000

Options:
  --udp          Forward UDP datagrams (default: TCP)
  --retries N    Retry lost SSH connections (0–10; default 0)

Retries cannot prompt for credentials or host keys. Existing connections
do not survive reconnect. SSH -L/-R/-D are not accepted here.
` + sshOptions,
			examples: `Expose a remote service on a local port
  sshore forward work:3000 8080
Expose a local service on a remote port
  sshore forward :3000 work:8080
Forward a remote UDP DNS service to local port 1053
  sshore forward --udp work:53 1053
`,
		},
		"daemon": {
			run: runDaemonCommand, group: groupAccount, summary: "Run the account daemon",
			max: 1,
			help: `Usage: sshore daemon [mount|forward]

Run the account daemon in the foreground. Clients start it automatically when needed.
The daemon owns shells and coordinates mounts and forwards.
It exits after 30 seconds without tasks or connections.
The mount and forward subcommands run isolated workers started by the daemon.
`,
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
			sort.Strings(names)
			fmt.Fprintf(&out, "\n%s\n", cliGroupNames[group])
			for _, name := range names {
				fmt.Fprintf(&out, "  %-11s %s\n", name, cliCommands[name].summary)
			}
		}
		out.WriteString("\n" + helpFooter)
		aliases := make([]string, 0, len(commandAliases))
		for alias, command := range commandAliases {
			aliases = append(aliases, alias+"="+command)
		}
		sort.Strings(aliases)
		out.WriteString("\nAliases: " + strings.Join(aliases, ", ") + "\n")
		_, err := io.WriteString(w, out.String())
		return err
	}
	if len(args) != 1 {
		return usage("usage: sshore help [COMMAND]")
	}
	topic := canonicalCommand(args[0])
	h := cliCommands[topic].help
	if h == "" {
		return usage("unknown help topic: %s", args[0])
	}
	_, err := io.WriteString(w, h)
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
		if strings.HasPrefix(line, "  sshore ") {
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
		return usage("2–32 hexadecimal characters are reserved for task IDs; choose another name")
	}
	return nil
}
