package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

var commandAliases = make(map[string]string)

func canonicalCommand(name string) string {
	return cmp.Or(commandAliases[name], name)
}

type cliSpec struct {
	program           bool
	aliases, flags    []string
	ssh               bool
	min, max          int
	summary, operands string
	run               func(cliArguments) error
}

type cliArguments struct {
	argv          []string
	mode          string
	command       string
	operands, ssh []string
	flags         map[string]bool
	ttl           time.Duration
}

func (a cliArguments) operand(index int) string {
	if index < len(a.operands) {
		return a.operands[index]
	}
	return ""
}

var startup = []string{"--no-login", "--no-profile", "--no-escape", "-t", "-tt"}
var cliCommands = map[string]cliSpec{
	"shell":        {run: runShell, summary: "Open a managed shell", aliases: []string{"sh", "go"}, ssh: true, program: true, flags: append(startup, "-T", "--breakaway"), max: 1, operands: "[HOST[:PATH]]"},
	"screen":       {run: runShell, summary: "Open a shell that survives disconnects", ssh: true, program: true, flags: startup, max: 1, operands: "[HOST[:PATH]]"},
	"ssh":          {run: runSSH, summary: "Attach to a remote workspace", ssh: true, min: 1, max: 2, operands: "HOST [shell/ID|ENDPOINT]"},
	"attach":       {run: runAttach, summary: "Resume a detached session", aliases: []string{"a"}, max: 1, operands: "[ID|FILE]"},
	"detach":       {run: runDetach, summary: "Leave the current shell running", aliases: []string{"d"}, flags: []string{"--ttl DURATION"}},
	"pslist":       {run: func(cliArguments) error { return local(frame{Op: "list"}, "") }, aliases: []string{"ps", "pstree"}, summary: "Show task details"},
	"kill":         {run: runKill, summary: "Stop a shell or confirm shutdown", max: 1, operands: "ID | --all", flags: []string{"--all"}},
	"daemon":       {run: func(cliArguments) error { return daemon(false) }, summary: "Run the daemon in the foreground"},
	"dial":         {run: runDial, flags: []string{"--vsock"}},
	"exec":         {run: runExec},
	"daemon-child": {run: runDaemonChild},
	"endpoint":     {run: func(cliArguments) error { return reportEndpoint(os.Stdin, os.Stdout) }},
}

func init() {
	for command, spec := range cliCommands {
		for _, alias := range spec.aliases {
			commandAliases[alias] = command
		}
	}
}

var sshFlags = []string{"-p PORT", "-i FILE", "-J HOST", "-F FILE", "-l USER", "-b ADDRESS", "-4", "-6", "-q", "-v", "-vv", "-vvv", "-o KEY=VALUE"}

func allows(flags []string, name string) bool {
	for _, flag := range flags {
		key, _, _ := strings.Cut(flag, " ")
		if name == key {
			return true
		}
	}
	return false
}

func (spec cliSpec) parse(args []string, command string) (cliArguments, error) {
	a := cliArguments{command: command, flags: make(map[string]bool)}
	for len(args) > 0 {
		arg := args[0]
		switch {
		case spec.program && arg == "--":
			if len(args) < 2 || args[1] == "" {
				return a, usage("expected -- followed by a command")
			}
			a.argv = args[1:]
			args = nil
			continue
		case arg == "--help" || arg == "-h":
			return a, errHelp
		case allows(spec.flags, arg):
			if a.flags[arg] {
				return a, usage("duplicate option %s", arg)
			}
			a.flags[arg] = true
			switch arg {
			case "-t", "-tt", "-T":
				if a.mode != "" {
					return a, usage("-t, -tt and -T are mutually exclusive")
				}
				a.mode = arg
			}
			if arg == "--ttl" {
				if len(args) < 2 {
					return a, usage("expected --ttl DURATION")
				}
				ttl, err := time.ParseDuration(args[1])
				if err != nil || ttl <= 0 {
					return a, usage("expected positive duration")
				}
				a.ttl = ttl
				args = args[1:]
			}
		case !strings.HasPrefix(arg, "-") && arg != "":
			a.operands = append(a.operands, arg)
		case spec.ssh:
			name, value, n := sshio.SplitOption(args)
			if !allows(sshFlags, name) {
				return a, usage("unsupported SSH option %q", arg)
			}
			if n == 0 {
				return a, usage("missing value for %s", name)
			}
			if name == "-o" {
				switch sshio.ConfigKey(value) {
				case "ciphers", "macs", "kexalgorithms", "hostkeyalgorithms", "pubkeyacceptedalgorithms", "compression", "localforward", "remoteforward", "dynamicforward":
					return a, usage("unsupported SSH option %s", sshio.ConfigKey(value))
				}
			}
			a.ssh = append(a.ssh, args[:n]...)
			args = args[n:]
			continue
		default:
			return a, usage("unexpected argument %q", arg)
		}
		args = args[1:]
	}
	if len(a.argv) > 0 && (a.flags["--no-login"] || a.flags["--no-profile"]) {
		return a, usage("login options require an interactive shell")
	}
	if len(a.operands) < spec.min || len(a.operands) > spec.max {
		return a, usage("see ssho-next %s --help", command)
	}
	if len(a.ssh) > 0 {
		if err := sshio.ValidateArgs(a.ssh); err != nil {
			return a, usage("%v", err)
		}
	}
	return a, nil
}

func showHelp(command string, w io.Writer) error {
	var out strings.Builder
	if command == "" {
		out.WriteString("Usage: ssho-next [COMMAND] [ARGS]\n\n")
		for _, name := range slices.Sorted(maps.Keys(cliCommands)) {
			spec := cliCommands[name]
			if spec.summary == "" {
				continue
			}
			if len(spec.aliases) > 0 {
				name += " (" + strings.Join(spec.aliases, ", ") + ")"
			}
			fmt.Fprintf(&out, "  %-22s %s\n", name, spec.summary)
		}
		out.WriteString("\nWith no command, attach to the workspace.\nUse ssho-next COMMAND --help for options.\n")
	} else {
		spec := cliCommands[command]
		fmt.Fprintf(&out, "%s\n\nUsage: ssho-next %s", spec.summary, command)
		if spec.ssh {
			out.WriteString(" [SSH OPTIONS]")
		}
		if spec.operands != "" {
			out.WriteString(" " + spec.operands)
		}
		for _, flag := range spec.flags {
			if !slices.Contains(strings.Fields(spec.operands), flag) {
				fmt.Fprintf(&out, " [%s]", flag)
			}
		}
		if spec.program {
			out.WriteString(" [-- PROGRAM [ARGS...]]")
		}
		out.WriteByte('\n')
		if spec.ssh {
			fmt.Fprintf(&out, "\nSSH options: %s\n", strings.Join(sshFlags, ", "))
		}
	}
	_, err := io.WriteString(w, out.String())
	return err
}
