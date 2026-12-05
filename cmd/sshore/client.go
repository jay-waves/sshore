package main

// The frontend owns terminal interaction; daemon-owned tasks outlive its
// connections. Remote operation requests are approved in the local terminal.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/shell"
	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	bolt "go.etcd.io/bbolt"
	xterm "golang.org/x/term"
)

// An interrupt cancels setup, but becomes terminal input after attachment.
// Recovery setup ignores repeated Ctrl+C so one cancellation cannot unwind
// multiple parent attachments. SIGTERM remains a cancellation in every phase.
type clientSignals struct {
	interactive atomic.Bool
	interrupts  chan struct{}
}

func watchClientSignals(signals <-chan os.Signal, recovering bool) (context.Context, *clientSignals, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &clientSignals{interrupts: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case sig := <-signals:
				if sig == os.Interrupt && s.interactive.Load() {
					select {
					case s.interrupts <- struct{}{}:
					default:
					}
				} else if sig != os.Interrupt || !recovering {
					cancel()
				}
			}
		}
	}()
	return ctx, s, func() {
		cancel()
		<-done
	}
}

type clientEvent struct {
	consoleSource    *commandConsole
	console          termui.ConsoleEvent
	keyAction        term.KeyAction
	inputFailure     bool
	transportLost    bool
	outputIncomplete bool
	m                *message
	input            []byte
	inputGeneration  uint64
	output           *terminalReadBuffer
	outputLen        int
	err              error
}

// Learn the current shell name before saving approval metadata.
func acceptSessionName(o *options, name string) error {
	if o.session != "" && o.command != "attach" {
		return nil
	}
	if err := validSession(name); err != nil {
		return fmt.Errorf("server returned an invalid shell name: %w", err)
	}
	o.session = name
	return nil
}

type sessionEnd struct {
	next                *sessionSwitch
	approval            *localApproval
	title, detail       string
	exit                bool
	localDaemonShutdown bool
	reconnect           bool
	retained            []retainedShell
}

func attachmentRequest(o options, terminalToken string, cols, rows int) message {
	termName := os.Getenv("TERM")
	if termName == "" {
		termName = "xterm-256color"
	}
	action := ""
	if o.command == "attach" {
		action = "existing"
	}
	sourceMachine, _ := localMachineIdentity()
	var argv []string
	if o.command == "sh" {
		argv = o.argv
	}
	canApprove := !o.redirectedPTY && (!o.local || o.hosted) && termName != "dumb"
	request := message{
		Type: "attach", SoftwareVersion: version, TreeKey: o.fromTree, Token: terminalToken,
		SourceHost: localHostname(), SourceShell: o.sourceShell, MachineID: sourceMachine, Instance: o.instance, Action: action,
		CanApprove: canApprove, Pinned: o.command == "sh" && o.pin,
		Heartbeat: !o.local && !o.redirectedPTY,
		NoProfile: o.noProfile && o.command == "sh", NoLogin: o.noLogin && o.command == "sh", Argv: argv,
		terminalDisplay: terminalDisplay{Cols: uint16(cols), Rows: uint16(rows), Term: termName},
	}
	if o.hold != nil {
		request.TreeKey = o.hold.treeKey
		if review := o.hold.review; review != nil && o.recovering && review.Connection.Instance == o.instance {
			request.ApprovalID = review.ID
			if !review.succeeded {
				request.Code = 1
			} else if review.Operations[0].Kind == listFiles {
				request.Directory = review.selectedDir
			}
		}
	}
	return request
}

var errShellAlreadyAttached = errors.New("shell already attached; detach the other connection first")

type shellParentRequiredError string

func (e shellParentRequiredError) Error() string { return string(e) }

func establishAttachment(control attachmentControl, request message, o *options, transports clientTransports) (message, int, error) {
	if err := streamMessage(control, request); err != nil {
		return message{}, 255, err
	}
	m, err := readMessage(control)
	if err != nil {
		return message{}, 255, fmt.Errorf("read shell readiness: %w", err)
	}
	if m.Type == "fatal" {
		_ = streamMessage(control, message{Type: "bye"})
		if m.SoftwareVersion == version {
			switch m.Reason {
			case "already_attached":
				return message{}, 1, errShellAlreadyAttached
			case "parent_required":
				return message{}, 1, shellParentRequiredError(m.Error)
			}
		}
		return message{}, 1, m.peerError("shell daemon")
	}
	if m.Type != "ready" {
		return message{}, 1, fmt.Errorf("unexpected attach handshake")
	}
	if err := checkPeerVersion(m.SoftwareVersion, "shell daemon"); err != nil {
		return message{}, 1, err
	}
	if m.Instance == 0 || o.instance != 0 && o.instance != m.Instance {
		return message{}, 1, fmt.Errorf("shell instance changed; refresh with sshore list")
	}
	if err := acceptSessionName(o, m.Name); err != nil {
		return message{}, 1, err
	}
	if o.hold != nil {
		if request.ApprovalID != "" {
			// ready precedes committing the terminal attachment. Keep the reservation
			// until the daemon accepts this result or the setup deadline expires.
			select {
			case <-o.hold.review.scope.Done():
			case <-time.After(requestTimeout):
				return message{}, 255, errors.New("approval return was not confirmed")
			}
		}
		o.hold.close()
		delete(transports, o.hold)
		o.hold = nil
	}
	o.fromTree = ""
	if warn, err := observeIdentityRoute(m.MachineID, o.host, o.ssh); err != nil {
		logutil.New(os.Stderr).Warn(fmt.Sprintf("Identity tracking failed: %s", cleanText(err.Error())))
	} else if warn {
		logutil.New(os.Stderr).Warn("Same identity through a new entry point; if this is a clone, reset that host's sshore state.")
	}
	o.instance = m.Instance
	return m, 0, nil
}

func recordClientAttachment(o options, m message) *participatingShell {
	if o.local {
		return nil
	}

	participation := &participatingShell{HostInfo: o.hostInfo, Host: o.host, Owner: m.Owner, Instance: o.instance, Name: o.session, State: taskActive,
		SourceShell: o.sourceShell, ClientAttached: true,
		Pinned: m.Pinned, PinUntil: m.PinUntil, PID: m.PID, Shell: m.Shell, Program: m.Program, Attachment: newOpaqueUID()}
	if err := updateHistory(func(tx *bolt.Tx) error {
		if err := removeRecentDetach(tx, TaskRef{Host: o.host, ID: o.instance}); err != nil {
			return err
		}
		return rememberRemoteAttachment(tx, o, *participation)
	}); err != nil {
		logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not save shell history: %s", cleanText(err.Error())))
		return nil
	}
	return participation
}

func runClientOnce(o options, transports clientTransports, panel *clientConsole, end *sessionEnd, retryDelay time.Duration, signals <-chan os.Signal, ready func(options) (from, parentID string)) (resultCode int, resultErr error) {
	attached := false
	var ended func()
	report := func(level termui.Color, title, detail string) {
		end.title, end.detail = title, detail
		if !end.exit {
			sessionNotice(level, title, detail)
		}
	}
	// Report after input shutdown and console restoration, including nested returns.
	defer func() {
		if ended != nil {
			ended()
			return
		}
		if attached && resultErr != nil {
			report(termui.Warning, fmt.Sprintf("Disconnected from %s (%s). Shell state unconfirmed.", cleanText(shellDisplayEndpoint(o)), sessionDisconnectReason(resultErr)), "")
		}
	}()
	signalCtx, interruptSignals, stopSignals := watchClientSignals(signals, o.recovering)
	defer stopSignals()
	// Cancel I/O before restoring the console, but keep signal handling installed
	// until the keyboard has stopped and terminal restoration has completed.
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()
	if !o.redirectedPTY && (!xterm.IsTerminal(int(os.Stdin.Fd())) || !xterm.IsTerminal(int(os.Stdout.Fd()))) {
		return 1, fmt.Errorf("an interactive terminal is required")
	}
	if !o.redirectedPTY {
		term.ResetInputModes()
	}
	var setupTimer *time.Timer
	if retryDelay > 0 {
		sessionNotice(termui.Info, fmt.Sprintf("Reconnecting to %s in %s. Ctrl+C to stop.", cleanText(shellDisplayEndpoint(o)), retryDelay), "")
		defer func() {
			if !attached {
				_ = term.FlushInput()
			}
		}()
		select {
		case <-ctx.Done():
			return 130, ctx.Err()
		case <-time.After(retryDelay):
		}
		setup, cancelSetup := context.WithCancelCause(ctx)
		ctx = setup
		setupTimer = time.AfterFunc(30*time.Second, func() { cancelSetup(context.DeadlineExceeded) })
		defer setupTimer.Stop()
		defer func() {
			if !attached && signalCtx.Err() != nil {
				resultCode, resultErr = 130, signalCtx.Err()
			} else if !attached && errors.Is(context.Cause(setup), context.DeadlineExceeded) {
				resultCode, resultErr = 255, fmt.Errorf("reconnect setup: %w", context.DeadlineExceeded)
			}
		}()
	}
	control, err := openClientTransportContext(ctx, &o, transports)
	if err != nil {
		return 1, fmt.Errorf("open shell connection: %w", err)
	}
	var stopSetupTransport func() bool
	if setupTimer != nil {
		// Closing the SSH connection also wakes control and terminal handshakes
		// on forwarded channels that have no working I/O deadlines.
		stopSetupTransport = context.AfterFunc(ctx, o.reusable.abort)
		defer stopSetupTransport()
	}
	defer control.Close()
	terminalStream, terminalToken, err := openTerminalEndpoint(ctx, o)
	if err != nil {
		return 255, fmt.Errorf("open shell terminal: %w", err)
	}
	defer terminalStream.Close()
	cols, rows, err := xterm.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		cols, rows, err = xterm.GetSize(int(os.Stdin.Fd()))
		if err != nil {
			cols, rows = 80, 24
		}
	}
	request := attachmentRequest(o, terminalToken, cols, rows)
	m, code, err := establishAttachment(control, request, &o, transports)
	if err != nil {
		return code, err
	}
	o.pin = m.Pinned
	heartbeat := request.Heartbeat && m.Pinned
	if setupTimer != nil {
		if !setupTimer.Stop() {
			return 255, fmt.Errorf("reconnect setup: %w", context.DeadlineExceeded)
		}
		if !stopSetupTransport() {
			return 130, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return 130, err
		}
	}
	if o.auditCommand != "" && !o.recovering && !o.reconnecting {
		event := "task_created"
		if request.Action == "existing" {
			event = "shell_attached"
		}
		auditAction(event, o.auditCommand)
	}
	participation := recordClientAttachment(o, m)
	var terminalStateConfirmed bool
	if participation != nil {
		defer func() {
			if !terminalStateConfirmed {
				participation.State = taskUnknown
				if err := updateHistory(func(tx *bolt.Tx) error {
					return setParticipationState(tx, *participation)
				}); err != nil {
					logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not update shell history: %s", cleanText(err.Error())))
				}
			}
		}()
	}
	if o.redirectedPTY {
		code, err := relayRedirectedTerminal(ctx, control, terminalStream)
		if err == nil {
			terminalStateConfirmed, end.exit = true, true
			return code, rememberShellExit(o)
		}
		return code, err
	}
	shellPID := m.PID

	confirmDetach := func(reply message) {
		terminalStateConfirmed = true
		if validSession(reply.Name) == nil {
			o.session = reply.Name
		}
		if participation == nil {
			return
		}
		participation.Name, participation.State = o.session, taskDetached
		participation.Pinned, participation.PinUntil = reply.Pinned, reply.PinUntil
		if o.hold != nil {
			participation.State = taskWaiting
		}
		if err := updateHistory(func(tx *bolt.Tx) error {
			return setParticipationState(tx, *participation)
		}); err != nil {
			logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not save detach history: %s", cleanText(err.Error())))
		}
	}
	restore, err := term.RawConsole()
	if err != nil {
		return 1, err
	}
	defer func() { restore(); _ = term.FlushInput() }()
	term.ResetInputModes()
	restoreTitle := term.SetTitle("sshore: " + shellDisplayEndpoint(o))
	defer restoreTitle()
	var console *commandConsole
	terminalOutput, flushOutput := term.OutputWriter()
	display := newAttachmentDisplay(terminalOutput, cols, !o.local && !m.Program && !o.noEscape && request.Term != "dumb")
	defer display.modes.RestoreScreen()
	defer func() { _ = flushOutput() }()
	defer func() { _ = display.reset() }()
	closeConsole := func() error {
		if console == nil {
			return nil
		}
		c := console
		console = nil
		c.close()
		if err := display.modes.EndConsole(terminalOutput); err != nil {
			return err
		}
		if err := display.output(c.output); err != nil {
			return err
		}
		return term.SyncMouse(&display.modes)
	}
	defer func() { _ = closeConsole() }()

	events := make(chan clientEvent, 32)
	// The writer waits for each shortcut before sending the next one.
	keyHandled := make(chan struct{}, 1)
	emit := func(e clientEvent) {
		select {
		case events <- e:
		case <-ctx.Done():
			if e.output != nil {
				terminalReadBuffers.Put(e.output)
			}
		}
	}
	emitAttachment := emit
	if heartbeat {
		var stopHeartbeat func()
		emitAttachment, stopHeartbeat = watchAttachmentHeartbeat(o.reusable.abort, emit)
		defer stopHeartbeat()
	}
	readAttachmentEvents(ctx, control, terminalStream, emitAttachment)
	if retryDelay > 0 {
		if err := term.FlushInput(); err != nil {
			return 1, err
		}
	}
	inputQueue := newClientInputQueue(16)
	startKeyboard := func() (func(), error) {
		readerCtx, stopReader := context.WithCancel(ctx)
		generation := inputQueue.generation.Load() + 1 // Zero marks non-keyboard events.
		emitKeyboard := func(e clientEvent) {
			e.inputGeneration = generation
			select {
			case events <- e:
			case <-readerCtx.Done():
			}
		}
		stop, err := term.StartKeyboard(readerCtx, func(data []byte, err error) {
			if len(data) > 0 {
				emitKeyboard(clientEvent{input: data})
			}
			if err != nil {
				emitKeyboard(clientEvent{err: err})
			}
		})
		if err != nil {
			stopReader()
			return nil, err
		}
		return func() { stopReader(); stop() }, nil
	}
	stopKeyboard, err := startKeyboard()
	if err != nil {
		return 1, err
	}
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		writeAttachmentInput(ctx, terminalStream, inputQueue, keyHandled, emit)
	}()
	defer func() {
		if heartbeat && signalCtx.Err() != nil {
			o.reusable.abort()
		}
		cancel()
		stopKeyboard()
		_ = terminalStream.Close()
		_ = control.Close()
		<-inputDone
	}()

	if o.handoffDone != nil {
		if err := o.handoffDone(ctx, nil); err != nil {
			return 1, fmt.Errorf("confirm shell handoff: %w", err)
		}
		o.handoffDone = nil
	}
	o.recovering = false
	o.reconnecting = false
	interruptSignals.interactive.Store(true)
	attached = true
	from, parentID := ready(o)

	connected := "Connected " + cleanText(shellDisplayEndpoint(o))
	if from != "" {
		connected += " from " + cleanText(from)
	}
	if o.command != "attach" {
		connected += " (sh)"
	}
	sessionNotice(termui.Info, connected, "")
	color := termui.ColorEnabled(os.Stdout)
	notice := func(level termui.Color, format string, args ...any) {
		if console != nil {
			return
		}
		_ = display.reset()
		fmt.Fprint(os.Stdout, termui.Format(color, level, format, args...))
	}
	resizeInterval := 100 * time.Millisecond
	if runtime.GOOS == "windows" {
		// Keep the nested ConPTY close to the display size while dragging.
		resizeInterval = 50 * time.Millisecond
	}
	ticker := time.NewTicker(resizeInterval)
	defer ticker.Stop()
	keys := term.Keys{Bypass: o.noEscape}
	var keyTimer *time.Timer
	defer func() {
		if keyTimer != nil {
			keyTimer.Stop()
		}
	}()
	var keySequenceTimeout <-chan time.Time
	armKeyTimeout := func() {
		if !keys.Pending() {
			if keyTimer != nil {
				keyTimer.Stop()
			}
			keySequenceTimeout = nil
			return
		}
		if keyTimer == nil {
			keyTimer = time.NewTimer(50 * time.Millisecond)
		} else {
			keyTimer.Reset(50 * time.Millisecond)
		}
		keySequenceTimeout = keyTimer.C
	}
	var transition clientTransition
	defer func() {
		end.reconnect = resultCode == 255 && heartbeat && transition.departure == nil &&
			transportio.IsConnectionLoss(resultErr)
	}()
	pending := &transition.pending
	resumeApprovalInput := func() error {
		if err := term.FlushInput(); err != nil {
			return err
		}
		inputQueue.unlock()
		stop, err := startKeyboard()
		if err == nil {
			stopKeyboard = stop
		}
		return err
	}
	advanceDetach := func(event detachEvent) error {
		switch step := transition.advance(event); step {
		case waitForTerminalExit:
			_ = control.SetReadDeadline(time.Now().Add(terminalCloseGrace))
		case detachUnconfirmed:
			return errors.New("detach response timed out; shell preservation is unconfirmed")
		case writeDetach, writeDetachWithWarning:
			if err := display.reset(); err != nil {
				return err
			}
			d := transition.departure
			if d.reserveTree() && o.hold == nil {
				hold, err := holdClientTree(o, m.TreeKey, transports, d.approval)
				if err != nil {
					if d.approval == nil {
						return err
					}
					// The helper can withdraw the offer before our input barrier finishes.
					transition.departure, transition.detachDeadline, transition.inputOffset = nil, nil, nil
					if err := resumeApprovalInput(); err != nil {
						return err
					}
					return streamMessage(control, message{Type: "approval_rejected", ApprovalID: d.approval.ID})
				}
				o.hold = hold
			}
			if err := streamMessage(control, d.message()); err != nil {
				return err
			}
			transition.detachSent()
			if step == writeDetachWithWarning {
				notice(termui.Warning, "\r\n[sshore] Input delivery unconfirmed; detaching.\r\n")
			}
		}
		return nil
	}
	var consoleRequest uint64
	var openingConsole bool
	var openingInput []byte
	queueKeys := func(batch []term.KeyEvent) error {
		if len(batch) == 0 {
			return nil
		}
		// A detach, new shell or console shortcut ends the batch.
		last := batch[len(batch)-1]
		if last.Action == term.KeyDetach {
			if transition.queueDetach(inputQueue, batch[:len(batch)-1], &clientDeparture{}) {
				return display.reset()
			}
		} else if inputQueue.offer(batch, nil) {
			switch last.Action {
			case term.KeyConsole:
				openingConsole = true
				openingInput = append(openingInput[:0], last.Data...)
			case term.KeyNew:
				pending.kind = "sh_child"
			}
			return display.input(batch, keys.InPaste())
		}
		return errors.New("terminal input stalled; closing connection; reconnect to check the shell")
	}
	detachFromConsole := func(request message) error {
		if !transition.queueDetach(inputQueue, nil, &clientDeparture{ttlNanos: request.TTLNanos}) {
			console.show("Terminal input queue is busy. Try again.")
			return nil
		}
		return closeConsole()
	}
	startChild := func(pin bool) error {
		pending.await("sh_child", "", 30*time.Second)
		return streamMessage(control, message{Type: "sh_child", Pinned: pin})
	}
	requestSessionTargets := func(purpose, ref string) error {
		consoleRequest++
		pending.await("session_targets", fmt.Sprintf("%s%d", purpose, consoleRequest), 5*time.Second)
		return streamMessage(control, message{Type: "session_targets", Action: pending.id, Name: ref, NativeTargets: o.local && o.routeParent == nil})
	}
	releaseOwnedTransport := func() {
		if t := o.reusable; t != nil && t.owner == o.instance {
			t.owner = 0
			delete(transports, t)
			t.close()
		}
	}
	requestConsoleInventory := func(name string) error {
		consoleRequest++
		pending.await("console_inventory", fmt.Sprintf("console:inventory:%d", consoleRequest), requestTimeout)
		return streamMessage(control, message{Type: "console_inventory", Action: pending.id, Name: name, terminalDisplay: terminalDisplay{Color: color, Cols: uint16(cols)}})
	}
	leaveConsole := func() error {
		if pending.kind == "session_targets" || pending.kind == "console_inventory" {
			pending.take()
		}
		if err := closeConsole(); err != nil {
			return err
		}
		return streamMessage(control, message{Type: "redraw"})
	}
	interrupt := func() error {
		if err := display.reset(); err != nil {
			return err
		}
		if target, switching := transition.pendingSwitch(); switching {
			if target != nil && target.to.handoffDone != nil {
				_ = target.to.handoffDone(ctx, context.Canceled)
			}
			if !transition.returnToSource(inputQueue, o) {
				return errors.New("terminal input queue is busy")
			}
			notice(termui.Info, "\r\n[sshore] Cancelled; returning to %s.\r\n", cleanText(o.session))
		} else if transition.departure == nil && !inputQueue.offer([]term.KeyEvent{{Data: []byte{3}}}, nil) {
			return errors.New("terminal input queue is busy")
		}
		return nil
	}
	// A remote frame proves the attachment was seen. Sample it off the terminal I/O path.
	var nextObservation time.Time
	var observations sync.WaitGroup
	defer observations.Wait()
	var heartbeatTicks <-chan time.Time
	if heartbeat {
		pulse := time.NewTicker(daemonHeartbeatInterval)
		defer pulse.Stop()
		heartbeatTicks = pulse.C
	}
	for {
		select {
		case <-heartbeatTicks:
			if err := streamMessage(control, message{Type: "pulse"}); err != nil {
				return 255, err
			}
		case <-console.escapeDeadline():
			console.clearInput()
		case <-interruptSignals.interrupts:
			if console != nil {
				if err := leaveConsole(); err != nil {
					return 255, err
				}
				continue
			}
			if err := interrupt(); err != nil {
				return 1, err
			}
		case <-ctx.Done():
			return 130, ctx.Err()
		case <-keySequenceTimeout:
			keySequenceTimeout = nil
			batch := keys.FlushPending()
			if transition.idle() {
				if err := queueKeys(batch); err != nil {
					return 255, err
				}
			}
		case <-pending.timeout:
			expired := pending.take()
			switch {
			case console != nil && expired.kind == "console_inventory":
				console.show("Inventory lookup timed out.")
			case console != nil:
				console.show("Session lookup timed out.")
			default:
				notice(termui.Warning, "\r\n[sshore] Session lookup timed out; staying here.\r\n")
			}
		case offset := <-transition.inputOffset:
			if err := streamMessage(control, transition.inputBarrier(offset)); err != nil {
				return 255, err
			}
		case <-transition.detachDeadline:
			if err := advanceDetach(detachDeadlineExpired); err != nil {
				return 255, err
			}
		case now := <-ticker.C:
			c, r, e := xterm.GetSize(int(os.Stdout.Fd()))
			if e == nil && (c != cols || r != rows) {
				cols, rows = c, r
				if err := display.resize(cols); err != nil {
					return 1, err
				}
				if err = streamMessage(control, message{Type: "resize", terminalDisplay: terminalDisplay{Cols: uint16(c), Rows: uint16(r)}}); err != nil {
					return 255, err
				}
			}
			if err := display.tick(now); err != nil {
				return 1, err
			}

		case e := <-events:
			if e.inputGeneration != 0 && e.inputGeneration != inputQueue.generation.Load()+1 {
				continue
			}
			if handled, err := console.displayEvent(e, terminalOutput); handled {
				if err != nil {
					return 1, err
				}
				continue
			}
			if e.consoleSource != nil {
				switch {
				case e.console.Closed:
					if err := leaveConsole(); err != nil {
						return 255, err
					}
				case e.console.Line != nil:
					command, ok := console.readCommand(*e.console.Line, panel.directory)
					if !ok {
						break
					}
					switch command.command {
					case "list", "pstree":
						if err := requestConsoleInventory(command.command); err != nil {
							return 255, err
						}
					case "detach":
						request, err := detachMessage(command)
						if err != nil {
							console.show(err.Error())
							break
						}
						if err := detachFromConsole(request); err != nil {
							return 255, err
						}
					case "exit":
						if err := leaveConsole(); err != nil {
							return 255, err
						}
					case "shell":
						if command.task.scope != taskLocal || command.startupDirectory != "" || len(command.values) > 1 || len(command.values) == 1 && !command.has("--live-on") {
							console.show("Usage: shell [--live-on]")
							break
						}
						if err := closeConsole(); err != nil {
							return 1, err
						}
						if err := startChild(command.has("--live-on")); err != nil {
							return 255, err
						}
					case "attach":
						ref := cmp.Or(command.task.ref, command.operand(0))
						if ref != "" && ref == parentID {
							if err := detachFromConsole(message{Type: "detach"}); err != nil {
								return 255, err
							}
							break
						}
						lookup := consoleAttachLookup
						if isTaskIDPrefix(ref) && strings.HasPrefix(parentID, ref) {
							lookup = consoleParentLookup
						}
						if err := requestSessionTargets(lookup, ref); err != nil {
							return 255, err
						}
					}
				}
				continue
			}
			if e.keyAction != term.KeyNone {
				var keyErr error
				if !transition.awaitingDetach() {
					switch e.keyAction {
					case term.KeyNew:
						if transition.departure == nil && pending.kind == "sh_child" {
							keyErr = startChild(false)
						}
					case term.KeyAttach:
						if transition.idle() {
							keyErr = requestSessionTargets(consoleAttachLookup, "")
						}
					case term.KeyConsole:
						openingConsole = false
						if !transition.idle() {
							openingInput = nil
							break
						}
						if keyErr = display.modes.BeginConsole(terminalOutput); keyErr != nil {
							break
						}
						host := o.host
						if o.local {
							host = "local"
						}
						panel.directory = ""
						console = openCommandConsole(ctx, emit, host, cols, color, true)
						if len(openingInput) > 0 && !console.editor.TryInput(openingInput) {
							keyErr = leaveConsole()
						}
						openingInput = nil
						if keyErr == nil && console != nil {
							keyErr = requestSessionTargets(consoleTargetLookup, "")
						}
					case term.KeyRedraw:
						keyErr = streamMessage(control, message{Type: "redraw"})
					}
				}
				keyHandled <- struct{}{}
				if keyErr != nil {
					return 255, keyErr
				}
				continue
			}
			if e.err != nil {
				if e.inputFailure {
					if err := advanceDetach(inputWriteFailed); err != nil {
						return 255, err
					}
					continue
				}
				if !e.transportLost {
					return 1, fmt.Errorf("read terminal input: %w", e.err)
				}
				return 255, fmt.Errorf("connection lost; reconnect to check the shell: %w", e.err)
			} else if e.output != nil {
				output := e.output[:e.outputLen]
				if participation != nil && time.Now().After(nextObservation) {
					seen := time.Now()
					nextObservation = seen.Add(time.Minute)
					row := *participation
					observations.Go(func() {
						_ = touchParticipation(row, seen)
					})
				}
				if transition.awaitingDetach() {
					terminalReadBuffers.Put(e.output)
					continue
				}
				if console != nil {
					if len(console.output)+len(output) <= 256*1024 {
						console.output = append(console.output, output...)
						terminalReadBuffers.Put(e.output)
						continue
					}
					if err := leaveConsole(); err != nil {
						terminalReadBuffers.Put(e.output)
						return 255, err
					}
				}
				err = display.output(output)
				terminalReadBuffers.Put(e.output)
				if err != nil {
					return 1, err
				}
				if err = term.SyncMouse(&display.modes); err != nil {
					return 1, fmt.Errorf("update terminal mouse mode: %w", err)
				}
			} else if e.input != nil && !transition.inputClosed {
				if openingConsole {
					if len(openingInput)+len(e.input) <= 64*1024 {
						openingInput = append(openingInput, e.input...)
					}
					continue
				}
				if console != nil {
					if !console.input(e.input) {
						if err := leaveConsole(); err != nil {
							return 255, err
						}
					}
					continue
				}
				if _, switching := transition.pendingSwitch(); switching {
					// Keep paste boundaries across reads while ordinary input is
					// suppressed. A pasted Ctrl+C must not cancel the handoff.
					bypass := keys.Bypass
					keys.Bypass = false
					keys.Feed(e.input)
					armKeyTimeout()
					keys.Bypass = bypass
					if keys.Interrupted {
						if err := interrupt(); err != nil {
							return 1, err
						}
					}
					continue
				}
				if !transition.idle() {
					continue
				}
				batch := keys.Feed(e.input)
				armKeyTimeout()
				if err := queueKeys(batch); err != nil {
					return 255, err
				}
			} else if e.m != nil {
				switch e.m.Type {
				case "input_drained":
					if err := advanceDetach(inputAcknowledged); err != nil {
						return 255, err
					}
				case "sh_child_error":
					pending.received("sh_child", "")
					notice(termui.Warning, "\r\n[sshore] %s\r\n", cleanText(e.m.Error))
				case "console_inventory":
					if console != nil && pending.received("console_inventory", e.m.Action) {
						console.show(consoleInventoryBody(e.m.Output, rows))
					}
				case "session_targets":
					if !pending.received("session_targets", e.m.Action) {
						continue
					}
					if e.m.Error != "" {
						if console != nil {
							console.show(e.m.Error)
						} else {
							notice(termui.Warning, "\r\n[sshore] %s\r\n", cleanText(e.m.Error))
						}
						continue
					}
					if validSession(e.m.Name) != nil {
						return 255, fmt.Errorf("invalid current session")
					}
					if err := validateSessionTargets(e.m.Targets); err != nil {
						return 255, err
					}
					o.session = e.m.Name
					if strings.HasPrefix(e.m.Action, consoleTargetLookup) {
						if console != nil {
							console.targets = e.m.Targets
							if e.m.Directory != "" {
								panel.directory = e.m.Directory
								if o.local {
									panel.localDirectory = panel.directory
								}
							}
							console.show("")
						}
						continue
					}
					if strings.HasPrefix(e.m.Action, consoleParentLookup) {
						if len(e.m.Targets) != 0 && e.m.Targets[0].Instance != taskNumber(parentID) {
							console.show("Ambiguous task ID. Use the full task ID to return to the parent.")
						} else if err := detachFromConsole(message{Type: "detach"}); err != nil {
							return 255, err
						}
						continue
					}
					if len(e.m.Targets) == 0 {
						const message = "No detached session on this host."
						if console != nil {
							console.show(message)
						} else {
							notice(termui.Info, "\r\n[sshore] %s\r\n", message)
						}
						continue
					}
					if err := closeConsole(); err != nil {
						return 1, err
					}
					if !transition.switchTo(inputQueue, selectedShellSwitch(o, e.m.Targets[0])) {
						notice(termui.Warning, "\r\n[sshore] terminal input queue is busy\r\n")
						if err := streamMessage(control, message{Type: "redraw"}); err != nil {
							return 255, err
						}
					}
				case "shell_route":
					pending.received("sh_child", "")
					if next := routedShellSwitch(o, e.m); next != nil && (console != nil || !transition.switchTo(inputQueue, next)) {
						go next.to.handoffDone(ctx, errors.New("client is switching sessions; try again"))
					}
				case "approval_request":
					if request.CanApprove && transition.idle() && !openingConsole && console == nil && validRequestID(e.m.ApprovalID) {
						inputQueue.lock()
						stopKeyboard()
						keys = term.Keys{Bypass: o.noEscape}
						armKeyTimeout()
						review, err := newApprovalRequest(o, shellPID, e.m)
						if err == nil {
							transition.queueDetach(inputQueue, nil, &clientDeparture{approval: &review})
							continue
						}
					}
					if err := streamMessage(control, message{Type: "approval_rejected", ApprovalID: e.m.ApprovalID}); err != nil {
						return 255, err
					}
					if transition.departure == nil && inputQueue.generation.Load()%2 != 0 {
						if err := resumeApprovalInput(); err != nil {
							return 1, err
						}
					}
				case "pin_failed":
					if err := advanceDetach(pinRejected); err != nil {
						return 255, err
					}
					if transition.departure == nil && inputQueue.generation.Load()%2 != 0 {
						if err := resumeApprovalInput(); err != nil {
							return 1, err
						}
					}
					if console != nil {
						console.show(cleanText(e.m.Error))
					} else {
						notice(termui.Warning, "\r\n[sshore] %s\r\n", cleanText(e.m.Error))
					}
				case "detach_requested":
					if err := closeConsole(); err != nil {
						return 1, err
					}
					if err := advanceDetach(daemonRequestedDetach); err != nil {
						return 255, err
					}
				case "detached":
					confirmDetach(*e.m)
					_ = streamMessage(control, message{Type: "bye"})
					end.next, end.approval = transition.detached(o)
					if end.next != nil || end.approval != nil {
						return 0, nil
					}
					releaseOwnedTransport()
					retention := pinDetail("", e.m.Pinned, e.m.PinUntil)
					ended = func() {
						title := "Detached from " + cleanText(shellDisplayEndpoint(o))
						if retention != "" {
							title += " (" + retention + ")"
						}
						hint, target := "Reconnect: ", o
						if m.Owner != 0 {
							hint = "Reconnect from its parent: "
							target.local = target.local || target.routeParent != nil
							target.routeParent, target.ssh = nil, nil
						}
						report("", title, hint+cleanText(reconnectCommand(target)))
					}
					return 0, nil
				case "exit":
					terminalStateConfirmed = true
					releaseOwnedTransport()
					exit := e.m
					end.exit, end.retained = true, exit.RetainedShells
					end.localDaemonShutdown = o.local && exit.DaemonShutdown
					ended = func() {
						reason := cleanText(exit.Reason)
						title := fmt.Sprintf("Exited %s (code %d)", cleanText(shellDisplayEndpoint(o)), exit.Code)
						if reason != "" && reason != "shell exited" && reason != fmt.Sprintf("exit status %d", exit.Code) &&
							!strings.HasPrefix(reason, "shell exited (code ") {
							title += ": " + reason
						}
						detail := ""
						if e.outputIncomplete {
							detail = "Final terminal output was incomplete."
						}
						report(termui.Info, title, detail)
						if end.localDaemonShutdown {
							return
						}
						if exitErr := rememberShellExit(o); exitErr != nil {
							logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not record shell exit: %s", cleanText(exitErr.Error())))
						}
					}
					return e.m.Code, nil
				case "fatal":
					return 1, errors.New(e.m.Error)
				}
			}
		}
	}
}

// A disconnected transport does not establish that the hosted shell exited.
func sessionDisconnectReason(err error) string {
	switch timeout, isTimeout := errors.AsType[net.Error](err); {
	case errors.Is(err, context.DeadlineExceeded), isTimeout && timeout.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return "connection closed"
	default:
		// Local phase timers currently return contextual errors rather than net.Error.
		if strings.Contains(err.Error(), "timed out") {
			return "timeout"
		}
		return "connection error"
	}
}

func sessionNotice(level termui.Color, title, detail string) {
	if title == "" {
		return
	}
	if detail != "" {
		title += "\n  " + detail
	}
	log := logutil.New(sessionNoticeOutput{os.Stderr})
	for _, line := range strings.Split(title, "\n") {
		if level == termui.Warning {
			log.Warn(line)
		} else {
			log.Info(line)
		}
	}
}

// Retain transport options in the reconnect hint, including custom ports and keys.
// Use POSIX shell quoting on Linux and PowerShell quoting on Windows.
func shellDisplayEndpoint(o options) string {
	if o.local {
		return localEndpointPrefix + o.session
	}
	return transportio.FormatEndpoint(o.host, o.session)
}

func reconnectCommand(o options) string {
	o = directShellOptions(o)
	quote := func(s string) string {
		if s != "" && strings.IndexFunc(s, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%_+=:,./-", r))
		}) < 0 {
			return s
		}
		if runtime.GOOS == "windows" {
			return "'" + strings.ReplaceAll(s, "'", "''") + "'"
		}
		return shell.QuotePOSIX(s)
	}
	selector := o.session
	if o.instance != 0 {
		selector = o.instance.String()
	}
	if o.local {
		identity := o.selectedID
		if identity == 0 {
			identity = o.instance
		}
		if identity != 0 {
			selector = identity.String()
		}
	}
	args := []string{"sshore", "attach", selector}
	if len(o.ssh) > 0 {
		args = append(args, "--ssh")
		args = append(args, o.ssh...)
	}
	for i := range args {
		args[i] = quote(args[i])
	}
	return strings.Join(args, " ")
}

// Session notices can be written while a terminal is in raw mode.
type sessionNoticeOutput struct{ out io.Writer }

func (w sessionNoticeOutput) Unwrap() io.Writer { return w.out }

func (w sessionNoticeOutput) Write(p []byte) (int, error) {
	_, err := io.WriteString(w.out, "\r\n"+strings.ReplaceAll(string(p), "\n", "\r\n"))
	if err != nil {
		return 0, err
	}
	return len(p), nil
}
