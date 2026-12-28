package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	xterm "golang.org/x/term"
)

const terminalCloseGrace = 2 * time.Second

type terminalReadBuffer [32 * 1024]byte

var terminalReadBuffers = sync.Pool{New: func() any { return new(terminalReadBuffer) }}

func watchAttachmentHeartbeat(abort func(), emit func(clientEvent)) (func(clientEvent), func()) {
	replies := make(chan struct{}, 1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		timeout := time.NewTimer(heartbeatTimeout)
		defer timeout.Stop()
		for {
			select {
			case <-stop:
				return
			case <-replies:
				timeout.Reset(heartbeatTimeout)
			case <-timeout.C:
				// A forwarded channel has no usable deadline and its Close
				// cannot wake a read when the SSH peer is unreachable.
				abort()
				return
			}
		}
	}()
	return func(e clientEvent) {
			if e.m != nil && e.m.Type == "alive" {
				select {
				case replies <- struct{}{}:
				default:
				}
				return
			}
			emit(e)
		}, func() {
			close(stop)
			<-done
		}
}

// Drain the terminal tail before publishing a confirmed exit. A data-stream
// failure can truncate the tail without invalidating the control frame.
func readAttachmentEvents(ctx context.Context, control attachmentControl, terminal io.Reader, emit func(clientEvent)) {
	var outputBytes atomic.Uint64
	outputProgress := make(chan struct{}, 1)
	outputDone := make(chan struct{})
	go func() {
		for {
			m, err := readMessage(control)
			if err != nil {
				emit(clientEvent{err: err, transportLost: true})
				return
			}
			event := clientEvent{m: &m}
			if m.Type == "exit" {
				var exit shellExit
				if err := m.decode(&exit); err != nil {
					emit(clientEvent{err: err, transportLost: true})
					return
				}
				event.exit = &exit
				deadline := time.NewTimer(5 * time.Second)
			drain:
				for outputBytes.Load() < exit.TerminalOffset {
					select {
					case <-outputProgress:
						deadline.Reset(5 * time.Second)
					case <-deadline.C:
						break drain
					case <-outputDone:
						break drain
					case <-ctx.Done():
						deadline.Stop()
						return
					}
				}
				deadline.Stop()
				exit.OutputIncomplete = exit.OutputIncomplete || outputBytes.Load() < exit.TerminalOffset
			}
			emit(event)
			if m.Type == "exit" || m.Type == "detached" || m.Type == "fatal" {
				return
			}
		}
	}()
	go func() {
		defer close(outputDone)
		for {
			buf := terminalReadBuffers.Get().(*terminalReadBuffer)
			n, e := terminal.Read(buf[:])
			if n > 0 {
				emit(clientEvent{output: buf, outputLen: n})
				outputBytes.Add(uint64(n))
				select {
				case outputProgress <- struct{}{}:
				default:
				}
			} else {
				terminalReadBuffers.Put(buf)
			}
			if e != nil {
				// The control stream can still have a confirmed exit in
				// flight when a relay closes the terminal connection.
				_ = control.SetReadDeadline(time.Now().Add(terminalCloseGrace))
				return
			}
		}
	}()
}

func clientEvents(ctx context.Context) (<-chan clientEvent, func(clientEvent)) {
	events := make(chan clientEvent, 32)
	return events, func(event clientEvent) {
		select {
		case events <- event:
		case <-ctx.Done():
			if event.output != nil {
				terminalReadBuffers.Put(event.output)
			}
		}
	}
}

// Redirected attachments forward bytes without the interactive command console.
func relayRedirectedTerminal(ctx context.Context, control attachmentControl, terminal io.ReadWriter) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fd := int(os.Stdin.Fd())
	if xterm.IsTerminal(fd) {
		state, err := xterm.MakeRaw(fd)
		if err != nil {
			return 1, err
		}
		defer xterm.Restore(fd, state)
	}
	events, emit := clientEvents(ctx)
	readAttachmentEvents(ctx, control, terminal, emit)
	go func() {
		// PTYs have no stdin half-close. Leave the terminal attached on EOF.
		_, _ = io.Copy(terminal, os.Stdin)
	}()
	for {
		select {
		case <-ctx.Done():
			return 1, ctx.Err()
		case event := <-events:
			switch {
			case event.output != nil:
				err := writeFull(os.Stdout, event.output[:event.outputLen])
				terminalReadBuffers.Put(event.output)
				if err != nil {
					return 1, err
				}
			case event.err != nil:
				return 1, event.err
			case event.exit != nil:
				if event.exit.OutputIncomplete {
					return event.exit.Code, fmt.Errorf("final terminal output was incomplete")
				}
				return event.exit.Code, nil
			case event.m != nil && event.m.Type == "fatal":
				return 1, peerError(*event.m, "shell daemon")
			}
		}
	}
}

type clientInputBatch struct {
	keys    []term.KeyEvent
	written chan<- uint64
}

type clientInputQueue chan clientInputBatch

func (q clientInputQueue) offer(keys []term.KeyEvent, written chan<- uint64) bool {
	select {
	case q <- clientInputBatch{keys: keys, written: written}:
		return true
	default:
		return false
	}
}

// The writer serializes bytes and shortcuts. A detach marker reports the
// offset after preceding writes. The control loop handles the daemon's reply.
func writeAttachmentInput(ctx context.Context, terminal io.Writer, queue <-chan clientInputBatch, handled <-chan struct{}, emit func(clientEvent)) {
	var offset uint64
	for {
		select {
		case <-ctx.Done():
			return
		case batch := <-queue:
			for _, key := range batch.keys {
				if key.Action != term.KeyNone {
					emit(clientEvent{keyAction: key.Action})
					select {
					case <-handled:
					case <-ctx.Done():
						return
					}
					continue
				}
				if err := writeFull(terminal, key.Data); err != nil {
					emit(clientEvent{err: err, inputFailure: true})
					return
				}
				offset += uint64(len(key.Data))
			}
			if batch.written != nil {
				batch.written <- offset
			}
		}
	}
}

// attachmentDisplay owns the local view. Only the original remote output is
// observed for mode restoration, including when buffered console output returns.
type attachmentDisplay struct {
	out   io.Writer
	modes term.InputState
	echo  *term.LinePrediction
}

func newAttachmentDisplay(out io.Writer, cols int, predict bool) *attachmentDisplay {
	d := &attachmentDisplay{out: out}
	if predict {
		// The Connected notice ends in CRLF on stderr before the event loop starts.
		stdout, outErr := os.Stdout.Stat()
		stderr, errErr := os.Stderr.Stat()
		d.echo = term.NewLinePrediction(cols, outErr == nil && errErr == nil && os.SameFile(stdout, stderr))
	}
	return d
}

func (d *attachmentDisplay) output(data []byte) error {
	rendered := data
	if d.echo != nil {
		rendered = d.echo.Output(data, time.Now())
	}
	if err := writeFull(d.out, rendered); err != nil {
		return err
	}
	d.modes.Observe(data)
	return nil
}

func (d *attachmentDisplay) input(keys []term.KeyEvent, paste bool) error {
	if d.echo == nil {
		return nil
	}
	if paste || len(keys) != 1 || keys[0].Action != term.KeyNone {
		return d.reset()
	}
	return writeFull(d.out, d.echo.Input(keys[0].Data, time.Now()))
}

func (d *attachmentDisplay) reset() error { return writeFull(d.out, d.echo.Reset()) }

func (d *attachmentDisplay) tick(now time.Time) error {
	return writeFull(d.out, d.echo.Tick(now))
}

func (d *attachmentDisplay) resize(cols int) error {
	return writeFull(d.out, d.echo.Resize(cols))
}

type commandConsole struct {
	escape   <-chan time.Time
	output   []byte
	editor   *termui.Console
	hostname string
	targets  []Shell
	attached bool
}

const consoleTargetLookup = "targets"
const consoleAttachLookup = "attach"
const consoleParentLookup = "parent"

const consoleHelp = `pslist (ps)       Show task details
list (ls)         List known destinations
attach [ID]  Resume a session (alias: a)
shell Open a temporary shell (alias: sh)
screen Open a shell that survives disconnects
exit              Close the command console`

func openCommandConsole(ctx context.Context, send func(clientEvent), hostname, directory string, width, rows int, color, attached bool) *commandConsole {
	c := &commandConsole{attached: attached, hostname: hostname}
	prompt := termui.FormatPrompt(color, "ssho> ")
	c.editor = termui.StartConsole(ctx, prompt, width, rows, color, directory, hostname, func(e termui.ConsoleEvent) {
		send(clientEvent{consoleSource: c, console: e})
	})
	return c
}

func (c *commandConsole) escapeDeadline() <-chan time.Time {
	if c == nil {
		return nil
	}
	return c.escape
}

func (c *commandConsole) input(data []byte) bool {
	if c.escape != nil {
		c.escape = nil
		data = append([]byte{27}, data...)
	}
	if len(data) == 1 {
		switch data[0] {
		case 27:
			c.escape = time.After(50 * time.Millisecond)
			return true
		case 3, 4:
			if c.attached {
				return false
			}
		}
	}
	return c.editor.TryInput(data)
}

// Discard events from old consoles and render output from the current one.
func (c *commandConsole) displayEvent(e clientEvent, out io.Writer) (bool, error) {
	if e.consoleSource != nil {
		if e.consoleSource != c {
			return true, nil
		}
		if e.console.Output != nil {
			return true, writeFull(out, e.console.Output)
		}
	}
	return false, nil
}

// Move to the end, then clear the whole Readline draft.
func (c *commandConsole) clearInput() {
	c.escape = nil
	c.editor.TryInput([]byte{5, 21})
}

type consoleCompleter struct {
	targets  []Shell
	attached bool
}

func (completion consoleCompleter) Do(line []rune, pos int) ([][]rune, int) {
	prefix := string(line[:pos])
	word := prefix
	candidates := []string{"attach", "exit", "help", "shell", "screen", "pslist", "list"}
	if completion.attached {
		candidates = append(candidates, "detach")
	}
	for alias, command := range commandAliases {
		if slices.Contains(candidates, command) {
			candidates = append(candidates, alias)
		}
	}
	command, rest, ok := strings.Cut(prefix, " ")
	if ok && canonicalCommand(command) == "attach" {
		word, candidates = rest, nil
		for _, target := range completion.targets {
			candidates = append(candidates, target.Instance.String())
		}
	}

	slices.Sort(candidates)
	var results [][]rune
	for _, candidate := range slices.Compact(candidates) {
		if suffix, ok := strings.CutPrefix(candidate, word); ok {
			results = append(results, []rune(suffix+" "))
		}
	}
	return results, len([]rune(word))
}

func (c *commandConsole) show(body string) {
	if c.editor != nil {
		c.editor.Show(body, consoleCompleter{targets: c.targets, attached: c.attached})
	}
}

func parseConsoleCommand(line string, attached bool) (cliArguments, error) {
	args, err := parseCommandLine(line)
	if err != nil {
		return cliArguments{}, err
	}
	if len(args) == 0 {
		return cliArguments{}, nil
	}
	name, operands := canonicalCommand(args[0]), args[1:]
	switch name {
	case "help", "exit":
		if len(operands) != 0 {
			return cliArguments{}, usage("%s does not accept arguments in the command console", name)
		}
		return cliArguments{command: name}, nil
	case "detach":
		if !attached {
			return cliArguments{}, usage("detach requires an attached shell")
		}
	case "attach", "shell", "screen", "pslist", "list":
	default:
		return cliArguments{}, usage("unknown command %q", args[0])
	}
	parsed, err := cliCommands[name].parse(operands, name)
	if err == nil && name == "attach" && (len(parsed.ssh) != 0 || len(parsed.values) != 0 ||
		parsed.operand(0) != "" && parsed.task.ref == "") {
		return cliArguments{}, usage("use attach [ID] in the command console")
	}
	return parsed, err
}

// Consume input and display built-in responses before dispatching work.
func (c *commandConsole) readCommand(line string) (cliArguments, bool) {
	parsed, err := parseConsoleCommand(line, c.attached)
	switch {
	case errors.Is(err, errHelp) || parsed.command == "help" && err == nil:
		help := consoleHelp
		if c.attached {
			help += "\ndetach [--ttl DURATION] Keep the shell and leave"
		}
		c.show(help + "\n\n" + strings.TrimRight(inventoryStateHelp, "\n"))
	case err != nil:
		c.show(err.Error())
	case parsed.command == "":
		c.show("")
	default:
		return parsed, true
	}
	return cliArguments{}, false
}

const consoleMoreRows = "… more rows in the standalone command on this host"

func consoleInventory(request consoleQuery) string {
	var body bytes.Buffer
	var err error
	switch canonicalCommand(request.Name) {
	case "list":
		err = writeDestinations(&body, int(request.Cols), request.Color)
	case "pslist":
		var inv inventory
		inv, err = collectInventory(true)
		writeListWidth(&body, inv, request.Current, request.Color, int(request.Cols))
	default:
		return "Unknown inventory command."
	}
	output := strings.TrimRight(body.String(), "\n")
	if err != nil {
		return strings.TrimRight(cleanText(err.Error())+"\n\n"+output, "\n")
	}
	return output
}

func consoleInventoryBody(body string, rows int) string {
	limit := max(1, rows-8)
	lines := strings.SplitN(body, "\n", limit+1)
	if len(lines) > limit {
		lines[limit] = consoleMoreRows
	}
	return strings.Join(lines, "\n")
}

func rootConsoleOptions(current options, command cliArguments) (*options, error) {
	if command.command == "attach" {
		next := &options{command: "attach", local: true, environment: current.environment,
			noEscape: current.noEscape, session: command.task.ref}
		return next, resolveDetachedAttach(next, 0)
	}
	next, err := shellOptions(command, selectedTask{})
	if err != nil {
		return nil, err
	}
	if !next.local {
		return nil, usage("use shell [:PATH] to open a shell on this host")
	}
	next.environment, next.noEscape = current.environment, current.noEscape
	return &next, nil
}

func (ended sessionEnd) summary(destination string) string {
	if exit := ended.exit; exit != nil {
		ended.title = fmt.Sprintf("Exited %s (code %d)", cleanText(shellDisplayEndpoint(*ended.source)), exit.Code)
		if reason := cleanText(exit.Reason); reason != "" && reason != "shell exited" && reason != fmt.Sprintf("exit status %d", exit.Code) &&
			!strings.HasPrefix(reason, "shell exited (code ") {
			ended.title += ": " + reason
		}
		if exit.OutputIncomplete {
			ended.detail = "Final terminal output was incomplete."
		}
	}
	if ended.title == "" {
		return ""
	}
	var notice strings.Builder
	notice.WriteString(ended.title)
	if ended.detail != "" {
		notice.WriteString("\n  " + ended.detail)
	}
	if destination != "" {
		notice.WriteString("\nNow in: " + cleanText(destination))
	}
	if ended.exit == nil {
		return notice.String()
	}
	children := ended.exit.Children
	if len(children) == 0 {
		notice.WriteString("\nNo child shells remain.")
		return notice.String()
	}
	notice.WriteString("\nThese shells now run independently:")
	const shown = 8
	for _, child := range children[:min(shown, len(children))] {
		host := child.Host
		if host == "" && !ended.source.local {
			host = ended.source.host
		}
		endpoint := formatCLIEndpoint(host, child.Instance.String())
		retention := retentionDetail(child.Screen, child.PinUntil)
		fmt.Fprintf(&notice, "\n  %s · %s", cleanText(endpoint), retention)
	}
	if more := len(children) - shown; more > 0 {
		fmt.Fprintf(&notice, "\n  … and %d more", more)
	}
	return notice.String()
}

func (c *shellClient) runRootConsole(current options, problem error, ended sessionEnd) (*options, error) {
	ctx, _, stopSignals := watchClientSignals(c.signals, false)
	defer stopSignals()
	restore, err := term.RawConsole()
	if err != nil {
		return nil, err
	}
	defer restore()
	terminalOutput, flush := term.OutputWriter()
	defer flush()
	screen := term.InputState{}
	if err := screen.BeginConsole(terminalOutput); err != nil {
		return nil, err
	}
	defer screen.EndConsole(terminalOutput)
	cols, rows, err := xterm.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		cols, rows = 80, 24
	}
	ctx, cancel := context.WithCancel(ctx)
	events, emit := clientEvents(ctx)
	color := termui.ColorEnabled(os.Stdout)
	if summary := ended.summary("local console"); summary != "" {
		log := logutil.New(sessionNoticeOutput{terminalOutput})
		for _, line := range strings.Split(summary, "\n") {
			log.Info(line)
		}
	}
	console := openCommandConsole(ctx, emit, localHostname(), c.localDirectory, cols, rows, color, false)
	defer console.editor.Close()
	stopKeyboard, err := term.StartKeyboard(ctx, func(data []byte, err error) {
		emit(clientEvent{input: data, err: err})
	})
	if err != nil {
		cancel()
		return nil, err
	}
	defer func() {
		cancel()
		stopKeyboard()
	}()
	results := make(chan string)
	var pendingInventory, queuedInventory string
	loadInventory := func(command string) {
		if pendingInventory != "" {
			queuedInventory = command
			return
		}
		pendingInventory = command
		go func() {
			body := consoleInventory(consoleQuery{Name: command, Color: color, Cols: uint16(cols)})
			select {
			case results <- body:
			case <-ctx.Done():
			}
		}()
	}
	body := "No shell attached. Type help for commands or exit to leave."
	if problem != nil {
		body += "\n" + cleanText(problem.Error())
	}
	console.show(consoleInventoryBody(body, rows))
	for {
		select {
		case <-console.escapeDeadline():
			console.clearInput()
		case <-ctx.Done():
			return nil, nil
		case result := <-results:
			completed := pendingInventory
			pendingInventory = ""
			if queuedInventory != "" && queuedInventory != completed {
				command := queuedInventory
				queuedInventory = ""
				loadInventory(command)
				continue
			}
			queuedInventory = ""
			console.show(consoleInventoryBody(result, rows))
		case event := <-events:
			if handled, err := console.displayEvent(event, terminalOutput); handled {
				if err != nil {
					return nil, err
				}
				continue
			}
			switch {
			case event.err != nil || event.console.Closed:
				return nil, nil
			case len(event.input) != 0:
				if !console.input(event.input) {
					return nil, nil
				}
			case event.console.Line != nil:
				command, ok := console.readCommand(*event.console.Line)
				if !ok {
					continue
				}
				switch command.command {
				case "exit":
					return nil, nil
				case "pslist", "list":
					loadInventory(command.command)
					continue
				}
				next, err := rootConsoleOptions(current, command)
				if err == nil {
					return next, nil
				}
				console.show(err.Error())
			}
		}
	}
}
