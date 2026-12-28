package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	xterm "golang.org/x/term"
)

type clientStream struct {
	net.Conn
	closeStream func()
	stop        func() bool
}

type decodedTerminal struct {
	net.Conn
	output io.Reader
}

func (t decodedTerminal) Read(p []byte) (int, error) { return t.output.Read(p) }

func ownClientTransport(ctx context.Context, stream net.Conn, cleanup func()) *clientStream {
	closeStream := sync.OnceFunc(func() {
		_ = stream.Close()
		if cleanup != nil {
			cleanup()
		}
	})
	return &clientStream{Conn: stream, closeStream: closeStream, stop: context.AfterFunc(ctx, closeStream)}
}

func (c *clientStream) Close() error {
	c.stop()
	c.closeStream()
	return nil
}

// The frontend owns these daemon leases. A true entry marks a lease referenced
// by the current, pending or parent route during a sweep.
type clientTransports map[*clientTransport]bool

type clientTransport struct {
	endpoint    DaemonEndpoint
	dialControl func(context.Context) (net.Conn, error)
	treeKey     string
	open        func(context.Context, TaskID) (net.Conn, error)
	close       func()
	abort       func()
	owner       TaskID
}

func (ts clientTransports) releaseUnreferenced(keepShells bool) {
	for t, keep := range ts {
		if keep || keepShells && t.owner != 0 {
			ts[t] = false
			continue
		}
		ts.release(t)
	}
}

func (ts clientTransports) release(t *clientTransport) {
	delete(ts, t)
	if t.close != nil {
		t.close()
	}
}

func (ts clientTransports) retainRoute(o *options) {
	if o == nil {
		return
	}
	for _, t := range []*clientTransport{o.hold, o.reusable} {
		if _, ok := ts[t]; ok {
			ts[t] = true
		}
	}
}

func (ts clientTransports) openTaskStream(ctx context.Context, o *options, t clientTransport) (net.Conn, error) {
	stream, err := t.open(ctx, o.instance)
	if err != nil {
		t.close()
		return nil, err
	}
	if ts == nil {
		return ownClientTransport(ctx, stream, t.close), nil
	}
	if o.command == "sh" {
		t.owner = o.instance
	}
	o.reusable = &t
	ts[&t] = false
	return ownClientTransport(ctx, stream, nil), nil
}

// The returned stream owns its cleanup. Reused attachments release only their
// own stream. A retained daemon lease can open another stream without reauthenticating.
func openTerminalEndpoint(ctx context.Context, o options) (stream net.Conn, token string, err error) {
	o.command = "attach"
	stream, err = openClientTransportContext(ctx, &o, nil)
	if err != nil {
		return nil, "", err
	}
	endpoint := stream
	timer := time.AfterFunc(5*time.Second, func() { endpoint.Close() })
	defer timer.Stop()
	defer func() {
		if err != nil {
			stream.Close()
		}
	}()
	var codec string
	if !o.local {
		codec = term.OutputCodec
	}
	reply, err := exchange[terminalOffer](stream, terminalOffer{Header: requestHeader("terminal_open"), Compression: codec})
	if err != nil {
		return stream, "", err
	}
	if err = checkPeerProtocol(reply.ProtocolVersion, "terminal endpoint"); err != nil {
		return stream, "", err
	}
	if reply.Type != "terminal_ready" || len(reply.Token) < 26 || len(reply.Token) > 128 {
		return stream, "", fmt.Errorf("invalid terminal endpoint")
	}
	if reply.Compression != codec {
		return stream, "", fmt.Errorf("terminal did not negotiate requested compression %q", codec)
	}
	if codec != "" {
		stream = decodedTerminal{Conn: stream, output: term.NewOutputReader(stream)}
	}
	return stream, reply.Token, nil
}

func holdClientTree(o options, key string, transports clientTransports) (*clientTransport, error) {
	o.command = "attach"
	ctx, cancel := context.WithCancel(context.Background())
	timeout := time.AfterFunc(requestTimeout, cancel)
	defer timeout.Stop()
	c, err := openClientTransportContext(ctx, &o, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	request := treeHold{requestHeader("tree_hold"), key}
	reply, err := exchange[Header](c, request)
	if err != nil || reply.Type != "tree_held" {
		cancel()
		c.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("reserve shell tree: %s", reply.Error)
	}
	lease := &clientTransport{treeKey: key, close: func() { c.Close(); cancel() }}
	transports[lease] = false
	return lease, nil
}

func openClientTransportContext(ctx context.Context, o *options, transports clientTransports) (stream net.Conn, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil && ctx.Err() != nil {
			if plain, ok := err.(*plainRemoteShell); ok && plain.client != nil {
				plain.client.Close()
			}
			err = ctx.Err()
		}
	}()
	if o.reusable != nil {
		if !o.routed {
			warnUnusedRouteForwarding(o)
		}
		stream, err := o.reusable.open(ctx, o.instance)
		if err != nil {
			return nil, err
		}
		return ownClientTransport(ctx, stream, nil), nil
	}
	if o.local {
		if o.hosted {
			c, err := openHostedTransport(ctx, *o)
			if err != nil {
				return nil, err
			}
			_ = c.SetDeadline(time.Time{})
			return ownClientTransport(ctx, c, nil), nil
		}
		return openLocalTask(ctx, o, transports)
	}
	if o.wslDistribution == "" && registeredWSL(o.host) {
		o.wslDistribution = o.host
	}
	stream, err = openRemoteShellTransport(ctx, o, transports)
	if o.wslDistribution == "" || !canPlainRemoteShell(*o) || !plainShellCause(err) {
		return stream, err
	}
	return nil, &plainRemoteShell{}
}

func openHostedTransport(ctx context.Context, o options) (net.Conn, error) {
	setup, err := resolveHostedShell(o.session, o.instance)
	if err != nil {
		return nil, err
	}
	if setup.Instance == 0 {
		return nil, fmt.Errorf("shell instance changed; refresh with ssho pslist")
	}
	return dialLocalSessionContext(ctx, setup.Daemon, setup.Instance, time.Now().Add(time.Second))
}

func openLocalTask(ctx context.Context, o *options, transports clientTransports) (net.Conn, error) {
	if o.selectedID != 0 || o.command != "sh" {
		c, uid, err := openNativeShell(ctx, o.session, o.selectedID)
		if err != nil {
			return nil, err
		}
		o.selectedID, o.instance = uid, uid
		_ = c.SetDeadline(time.Time{})
		return ownClientTransport(ctx, c, nil), nil
	}

	setup, err := startLocalSessionContext(ctx, *o)
	if err != nil {
		return nil, err
	}
	o.selectedID, o.session, o.instance = setup.Instance, setup.Instance.String(), setup.Instance
	open := func(ctx context.Context, uid TaskID) (net.Conn, error) {
		c, err := dialLocalSessionContext(ctx, setup.Daemon, uid, time.Now().Add(5*time.Second))
		if err == nil {
			_ = c.SetDeadline(time.Time{})
		}
		return c, err
	}
	stop, _, err := claimShellOwner(context.Background(), func() (net.Conn, error) {
		return open(ctx, setup.Instance)
	}, setup.Instance)
	if err != nil {
		return nil, err
	}
	return transports.openTaskStream(ctx, o, clientTransport{open: open, close: stop})
}

type shellClient struct {
	signals        chan os.Signal
	transports     clientTransports
	parents        []*options
	localDirectory string
	endpoint       string
	returnEnd      *sessionEnd
	retryDelay     time.Duration
}

func (c *shellClient) prune(current *options) {
	c.transports.retainRoute(current)
	for _, parent := range c.parents {
		c.transports.retainRoute(parent)
	}
	c.transports.releaseUnreferenced(true)
}

func (c *shellClient) reportReturn(destination string) {
	if end := c.returnEnd; end != nil {
		sessionNotice(termui.Info, end.summary(destination), "")
		c.returnEnd = nil
	}
}

func runClient(o options) (int, error) {
	c := shellClient{signals: make(chan os.Signal, 1), transports: make(clientTransports)}
	c.localDirectory, _ = os.Getwd()
	defer c.transports.releaseUnreferenced(false)
	signal.Notify(c.signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(c.signals)

	var menu *options
	lastExit := 0
	for {
		c.prune(&o)
		var end sessionEnd
		code, err := c.attach(o, &end)
		if o.redirectedPTY {
			return code, err
		}
		if end.source != nil {
			o = *end.source
			menu = nil
		}
		if end.exit != nil && o.local && end.exit.DaemonShutdown {
			sessionNotice(termui.Info, end.summary("calling terminal"), "")
			return code, err
		}
		if end.next != nil {
			// Save the source before dialing. Failed and completed children
			// both return by popping the same parent.
			if !end.next.recovering {
				c.parents = append(c.parents, end.source)
			}
			o = *end.next
			continue
		}
		if end.reconnect {
			c.reconnect(&o)
		}
		if end.reconnect || c.retryDelay > 0 && (transportio.IsConnectionLoss(err) || errors.Is(err, errShellAlreadyAttached)) {
			c.retryDelay = min(max(reconnectDelay, 2*c.retryDelay), 16*reconnectDelay)
			continue
		}
		if c.retryDelay > 0 && err != nil {
			switch _, parentRequired := errors.AsType[shellParentRequiredError](err); {
			case errors.Is(err, context.Canceled):
				sessionNotice(termui.Info, "Reconnect canceled.", cleanText(reconnectCommand(o)))
			case parentRequired:
				sessionNotice(termui.Warning, "Reconnect stopped. Open the parent shell's command console with Ctrl+B s, then run the attach command.", "attach "+o.instance.String())
			default:
				sessionNotice(termui.Warning, "Reconnect stopped.", cleanText(reconnectCommand(o)))
			}
		}
		c.retryDelay = 0
		if !o.recovering {
			lastExit = code
		} else if err != nil {
			c.reportReturn("")
			logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not return to %s: %s", cleanText(shellDisplayEndpoint(o)), cleanText(err.Error())))
			if o.handoffDone != nil {
				_ = o.handoffDone(context.Background(), err)
			}
		}
		if n := len(c.parents); n > 0 {
			parent := c.parents[n-1]
			c.parents = slices.Delete(c.parents, n-1, n)
			if end.exit != nil {
				c.returnEnd = &end
			}
			// Report a failed launch only after its source terminal is restored.
			if report := o.handoffDone; report != nil && !o.recovering {
				parent.handoffDone = func(ctx context.Context, _ error) error { return report(ctx, err) }
			}
			if err != nil && !o.recovering {
				logutil.New(os.Stderr).Warn(cleanText(err.Error()))
			}
			o = *parent
			o.command, o.recovering = "attach", true
			continue
		}
		if o.recovering && o.local {
			root := o
			menu = &root
		}
		if err != nil && menu == nil {
			return code, err
		}
		if menu == nil {
			menu = end.source
		}
		if menu == nil || !menu.local || len(o.argv) != 0 && end.exit != nil {
			if end.exit != nil {
				sessionNotice(termui.Info, end.summary("calling terminal"), "")
			}
			return code, err
		}
		next, menuErr := c.runRootConsole(*menu, err, end)
		if menuErr != nil {
			return 1, menuErr
		}
		if next == nil {
			return lastExit, nil
		}
		o = *next
	}
}

func (c *shellClient) reconnect(o *options) {
	o.command, o.argv, o.reconnecting = "attach", nil, true
	stale := o.reusable
	if stale == nil {
		return
	}
	c.transports.release(stale)
	o.reusable = nil
	for _, parent := range c.parents {
		if parent.reusable == stale {
			parent.reusable, parent.reconnecting = nil, true
			if parent.hold != nil {
				c.transports.release(parent.hold)
				parent.hold = nil
			}
		}
	}
}

func applyRecentConnection(o *options) error {
	connection, err := selectRecentConnection(o.host)
	if err != nil {
		return err
	}
	if r := connection; r != nil {
		o.host = r.Host
		applyConnectionOptions(o, *r)
		return nil
	}
	if o.host == "" {
		return usage("no recent connection; use ssho attach HOST or ssho shell HOST")
	}
	return nil
}

func selectRecentConnection(host string) (*Connection, error) {
	records, err := recentConnections()
	if err != nil {
		return nil, err
	}
	for i := range records {
		if host == "" || host == records[i].Host {
			return &records[i], nil
		}
	}
	return nil, nil
}

func applyConnectionOptions(o *options, r Connection) {
	ssh := r.SSH
	if len(transportio.DiagnosticOptions(o.ssh)) != 0 {
		ssh = transportio.WithoutDiagnostics(ssh)
	}
	if o.portOverrideOnly {
		o.ssh = transportio.AppendWithoutPort(o.ssh, ssh)
		o.sshDirectory = r.Directory
		o.portOverrideOnly = false
	} else if len(transportio.RouteArgs(o.ssh)) == 0 {
		o.ssh = append(o.ssh, ssh...)
		o.sshDirectory = r.Directory
	}
}

func warnUnusedRouteForwarding(o *options) {
	args := transportio.WithoutForwarding(o.ssh)
	if len(args) != len(o.ssh) {
		logSSHWarning(os.Stderr, ignoredSSHForwarding(o.host))
		o.ssh = args
	}
}

func rememberRemoteAttachment(o options, shell Shell) error {
	record := Connection{Host: o.host, SSH: transportio.RouteArgs(o.ssh)}
	if len(record.SSH) > 0 {
		record.Directory = o.sshDirectory
		if record.Directory == "" {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			record.Directory = cwd
		}
	}
	shell.HostInfo, shell.Host, shell.State = o.HostInfo, o.host, taskActive
	shell.Route = &record
	return historyWrite("History.Attach", shell, &struct{}{})
}

func exchange[Reply any](c io.ReadWriter, request any) (Reply, error) {
	if err := writeControlJSON(c, request); err != nil {
		var zero Reply
		return zero, err
	}
	return receive[Reply](c)
}

func selectedShellSwitch(o options, selected Shell) *options {
	target := o
	target.routed = false
	target.command, target.session = "attach", selected.Instance.String()
	target.instance, target.selectedID = selected.Instance, selected.Instance
	target.hosted = o.local && selected.Hosted
	target.argv = nil
	return &target
}

func routedShellSwitch(parent options, offer *routeOffer) *options {
	if offer.Instance == 0 || len(offer.Token) != 64 || len(offer.HandoffToken) != 64 {
		return nil
	}
	if offer.Command != "sh" && offer.Command != "attach" {
		return nil
	}
	token, handoff := offer.Token, offer.HandoffToken
	target := options{
		command: offer.Command, host: parent.host, HostInfo: parent.HostInfo, session: offer.Instance.String(), instance: offer.Instance,
		local: parent.local, hosted: parent.hosted, reusable: parent.reusable,
		argv: offer.Argv, pin: offer.Pinned, noLogin: offer.NoLogin, noProfile: offer.NoProfile, noEscape: offer.NoEscape,
		handoffDone: func(ctx context.Context, result error) error {
			return confirmShellRoute(ctx, parent, token, handoff, result)
		},
	}
	if parent.local && !parent.hosted {
		target.selectedID = offer.Instance
		target.hosted = offer.Hosted
	} else {
		target.routed = true
		target.ssh, target.sshDirectory, target.environment = parent.ssh, parent.sshDirectory, parent.environment
	}
	return &target
}

func confirmShellRoute(ctx context.Context, parent options, token, handoffToken string, result error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req := routeConfirmation{Instance: parent.instance, Token: token, HandoffToken: handoffToken}
	if result != nil {
		req.Error = cleanText(result.Error())
	}
	return callShellRPC(ctx, parent.reusable, "Shell.Confirm", req, &struct{}{})
}

func resolveDetachedAttach(o *options, parent TaskID) error {
	kind := "shell"
	if parent != 0 && currentShell().Hosted {
		kind = "hosted"
	}
	query := taskQuery{Kind: kind, Parent: parent, Ref: o.session, Detached: true}
	query.Recent = query.Ref == ""
	rows, err := queryRegisteredTasks(query)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		if query.Recent {
			return fmt.Errorf("no detached local shells; use ssho shell")
		}
		return missingAttachTarget(query.Ref)
	}
	target := rows[0]
	o.session, o.selectedID, o.instance, o.hosted = target.Ref.ID.String(), target.Ref.ID, target.instance(), target.Hosted
	return nil
}

const detachTimeout = 5 * time.Second

// Only the attachment event loop changes this state. A pending reply can propose
// a destination. It becomes a departure only when its ordered input marker fits
// in the queue, and becomes the next session only on a confirmed detach.
type clientTransition struct {
	pending     clientReply
	departure   clientDeparture
	inputClosed bool
}

type clientReply struct {
	kind    string
	timeout <-chan time.Time
	done    <-chan lookupResult
}

type lookupResult struct {
	targetReply
	output string
	err    error
}

func (r *clientReply) take() clientReply {
	old := *r
	*r = clientReply{}
	return old
}

// Each lookup owns its reply channel. Leaving the console drops late replies.
func (r *clientReply) start(ctx context.Context, kind string, query func(context.Context, *lookupResult) error) {
	done := make(chan lookupResult, 1)
	*r = clientReply{kind: kind, done: done}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		var result lookupResult
		result.err = query(ctx, &result)
		done <- result
	}()
}

type clientDeparture struct {
	sent          bool
	ttl           time.Duration
	byDaemon      bool // The daemon already pinned the session before requesting detach.
	inputOffset   <-chan uint64
	replyDeadline <-chan time.Time
	next          *options
}

func (d *clientDeparture) reserveTree() bool {
	return !d.byDaemon && d.next != nil
}

func (d *clientDeparture) message() detachRequest {
	if d.byDaemon || d.reserveTree() {
		return detachRequest{Header: Header{Type: "detach"}, Switch: true}
	}
	return detachRequest{Header: Header{Type: "detach"}, TTLNanos: d.ttl.Nanoseconds()}
}

func (d *clientDeparture) active() bool { return d.replyDeadline != nil }

func (t *clientTransition) idle() bool { return !t.departure.active() && t.pending.kind == "" }

func (t *clientTransition) pendingSwitch() (*options, bool) {
	return t.departure.next, t.departure.next != nil || t.pending.kind != ""
}

func (t *clientTransition) queueDetach(q clientInputQueue, keys []term.KeyEvent, d clientDeparture) bool {
	// A late write from a rejected detach must not satisfy a later attempt.
	written := make(chan uint64, 1)
	if t.departure.active() || !q.offer(keys, written) {
		return false
	}
	t.pending.take()
	d.inputOffset = written
	d.replyDeadline = time.After(detachTimeout)
	t.departure = d
	return true
}

func (t *clientTransition) switchTo(q clientInputQueue, next *options) bool {
	return t.idle() && t.queueDetach(q, nil, clientDeparture{next: next})
}

func (t *clientTransition) returnToSource(q clientInputQueue, source options) bool {
	source.command, source.recovering = "attach", true
	if !t.departure.active() {
		return t.queueDetach(q, nil, clientDeparture{next: &source})
	}
	t.departure.next = &source
	return true
}

func (t *clientTransition) inputBarrier(offset uint64) inputBarrier {
	t.departure.inputOffset = nil
	return inputBarrier{Header{Type: "input_barrier"}, offset}
}

func (t *clientTransition) daemonDetach() bool {
	t.pending.take()
	t.departure.byDaemon = true
	return !t.departure.active()
}

func (d *clientDeparture) inputDrained() bool {
	return d.active() && d.inputOffset == nil && !d.sent
}

// Start the reply budget after the control write succeeds.
func (d *clientDeparture) detachSent() {
	d.sent = true
	d.replyDeadline = time.After(detachTimeout)
	d.inputOffset = nil
}

func (d *clientDeparture) detached(source options) *options {
	if !d.sent {
		return nil
	}
	next := d.next
	if next != nil && source.hold != nil {
		if next.recovering {
			next.hold = source.hold
		} else {
			next.fromTree = source.hold.treeKey
		}
	}
	return next
}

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
	consoleSource *commandConsole
	console       termui.ConsoleEvent
	keyAction     term.KeyAction
	inputFailure  bool
	transportLost bool
	m             *Header
	exit          *shellExit
	input         []byte
	output        *terminalReadBuffer
	outputLen     int
	err           error
}

type sessionEnd struct {
	source        *options
	next          *options
	title, detail string
	exit          *shellExit
	reconnect     bool
}

func attachmentRequest(o options, terminalToken string, cols, rows int) attachRequest {
	sourceMachine, _ := localMachineIdentity()
	opts := attachOptions{
		TreeKey: o.fromTree, Existing: o.command == "attach",
		Term: cmp.Or(os.Getenv("TERM"), "xterm-256color"), Size: ptySize{Cols: max(cols, 1), Rows: max(rows, 1)},
	}
	if o.hold != nil {
		opts.TreeKey = o.hold.treeKey
	}
	if o.command == "sh" {
		opts.Argv, opts.Pin, opts.NoProfile, opts.NoLogin = o.argv, o.pin, o.noProfile, o.noLogin
	}
	return attachRequest{
		Header: requestHeader("attach"), Token: terminalToken, SourceHost: localHostname(), MachineID: sourceMachine,
		Instance: o.instance, Heartbeat: !o.local && !o.redirectedPTY, Options: opts,
	}
}

var errShellAlreadyAttached = errors.New("shell already attached; detach the other connection first")

type shellParentRequiredError string

func (e shellParentRequiredError) Error() string { return string(e) }

func establishAttachment(control attachmentControl, request attachRequest, o *options, transports clientTransports) (shellReady, int, error) {
	if err := streamMessage(control, request); err != nil {
		return shellReady{}, 255, err
	}
	m, err := receive[shellReady](control)
	if err != nil {
		return shellReady{}, 255, fmt.Errorf("read shell readiness: %w", err)
	}
	if m.Type == "fatal" {
		_ = streamMessage(control, Header{Type: "bye"})
		if m.ProtocolVersion == protocolVersion {
			switch m.Reason {
			case "already_attached":
				return shellReady{}, 1, errShellAlreadyAttached
			case "parent_required":
				return shellReady{}, 1, shellParentRequiredError(m.Error)
			}
		}
		return shellReady{}, 1, peerError(m.Header, "shell daemon")
	}
	if m.Type != "ready" {
		return shellReady{}, 1, fmt.Errorf("unexpected attach handshake")
	}
	if err := checkPeerProtocol(m.ProtocolVersion, "shell daemon"); err != nil {
		return shellReady{}, 1, err
	}
	if m.Session.Instance == 0 || o.instance != 0 && o.instance != m.Session.Instance {
		return shellReady{}, 1, fmt.Errorf("shell instance changed; refresh with ssho pslist")
	}
	if o.hold != nil {
		transports.release(o.hold)
		o.hold = nil
	}
	o.fromTree = ""
	if warn, err := observeIdentityRoute(m.MachineID, o.host, o.ssh); err != nil {
		logutil.New(os.Stderr).Warn(fmt.Sprintf("Identity tracking failed: %s", cleanText(err.Error())))
	} else if warn {
		logutil.New(os.Stderr).Warn("Same identity through a new entry point; if this is a clone, reset that host's ssho state.")
	}
	o.instance = m.Session.Instance
	return m, 0, nil
}

func (c *shellClient) attach(o options, end *sessionEnd) (resultCode int, resultErr error) {
	transports, retryDelay := c.transports, c.retryDelay
	var parentID TaskID
	if n := len(c.parents); n > 0 {
		parent := c.parents[n-1]
		parentID = cmp.Or(parent.selectedID, parent.instance)
	}
	localConsole := o.local && parentID == 0
	// Report only after keyboard shutdown and console restoration.
	defer func() {
		if end.exit != nil && !o.local {
			if err := forgetShell(o.host, o.instance); err != nil {
				logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not record shell exit: %s", cleanText(err.Error())))
			}
		} else if end.source != nil && resultErr != nil {
			end.title = fmt.Sprintf("Disconnected from %s (%s). Shell state unconfirmed.", cleanText(shellDisplayEndpoint(o)), sessionDisconnectReason(resultErr))
			sessionNotice(termui.Warning, end.title, "")
		} else if end.exit == nil && end.title != "" && !localConsole {
			sessionNotice(termui.Info, end.title, end.detail)
		}
	}()
	signalCtx, interruptSignals, stopSignals := watchClientSignals(c.signals, o.recovering)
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
			if end.source == nil {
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
			if end.source == nil && signalCtx.Err() != nil {
				resultCode, resultErr = 130, signalCtx.Err()
			} else if end.source == nil && errors.Is(context.Cause(setup), context.DeadlineExceeded) {
				resultCode, resultErr = 255, fmt.Errorf("reconnect setup: %w", context.DeadlineExceeded)
			}
		}()
	}
	control, err := openClientTransportContext(ctx, &o, transports)
	if plain, ok := err.(*plainRemoteShell); ok {
		if handled, err := handoffPlainRemoteShell(o); handled {
			if plain.client != nil {
				plain.client.Close()
			}
			return commandResult(err)
		}
		return runPlainRemoteShell(ctx, o, plain.client)
	}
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
	heartbeat := request.Heartbeat && m.Session.Pinned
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
		if request.Options.Existing {
			event = "shell_attached"
		}
		auditAction(event, o.auditCommand)
	}
	if !o.local {
		if err := rememberRemoteAttachment(o, m.Session); err != nil {
			logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not save shell connection: %s", cleanText(err.Error())))
		}
	}
	if o.redirectedPTY {
		code, err := relayRedirectedTerminal(ctx, control, terminalStream)
		if err == nil && !o.local {
			return code, forgetShell(o.host, o.instance)
		}
		return code, err
	}
	restore, err := term.RawConsole()
	if err != nil {
		return 1, err
	}
	defer func() { restore(); _ = term.FlushInput() }()
	term.ResetInputModes()
	restoreTitle := term.SetTitle("ssho: " + shellDisplayEndpoint(o))
	defer restoreTitle()
	var console *commandConsole
	terminalOutput, flushOutput := term.OutputWriter()
	display := newAttachmentDisplay(terminalOutput, cols, !o.local && !m.Program && !o.noEscape && request.Options.Term != "dumb")
	defer display.modes.RestoreScreen()
	defer func() { _ = flushOutput() }()
	defer func() { _ = display.reset() }()
	closeConsole := func() error {
		if console == nil {
			return nil
		}
		c := console
		console = nil
		c.editor.Close()
		if err := display.modes.EndConsole(terminalOutput); err != nil {
			return err
		}
		if err := display.output(c.output); err != nil {
			return err
		}
		return term.SyncMouse(&display.modes)
	}
	defer func() { _ = closeConsole() }()

	events, emit := clientEvents(ctx)
	// The writer waits for each shortcut before sending the next one.
	keyHandled := make(chan struct{}, 1)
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
	inputQueue := make(clientInputQueue, 16)
	resize := make(chan term.ResizeEvent, 1)
	stopKeyboard, err := term.StartShellKeyboard(ctx, func(data []byte, err error) {
		if len(data) > 0 {
			emit(clientEvent{input: data})
		}
		if err != nil {
			emit(clientEvent{err: err})
		}
	}, resize)
	if err != nil {
		return 1, err
	}
	// Catch size changes during setup.
	var initialSize term.ResizeEvent
	select {
	case resize <- initialSize:
	default:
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
	o.auditCommand = ""
	end.source = &o
	c.retryDelay = 0
	c.prune(&o)
	endpoint := shellDisplayEndpoint(o)
	c.reportReturn(endpoint)
	connected := "Connected " + cleanText(endpoint)
	if c.endpoint != "" && c.endpoint != endpoint {
		connected += " from " + cleanText(c.endpoint)
	}
	c.endpoint = endpoint
	connected += " (" + attachmentDetail(m.Session.Pinned) + ")"
	sessionNotice(termui.Info, connected, "")
	color := termui.ColorEnabled(os.Stdout)
	notice := func(level termui.Color, message string) {
		if console != nil {
			console.show(message)
			return
		}
		_ = display.reset()
		fmt.Fprint(os.Stdout, termui.Format(color, level, "\r\n[ssho] %s\r\n", message))
	}
	var echoDeadline time.Time
	var echoWake <-chan time.Time
	var keys term.Keys
	keyTimer := time.NewTimer(0)
	keyTimer.Stop()
	defer keyTimer.Stop()
	var transition clientTransition
	defer func() {
		end.reconnect = resultCode == 255 && heartbeat && !transition.departure.active() &&
			transportio.IsConnectionLoss(resultErr)
	}()
	pending := &transition.pending
	departure := &transition.departure
	sendDetach := func(unconfirmed bool) error {
		if err := display.reset(); err != nil {
			return err
		}
		if departure.reserveTree() && o.hold == nil {
			hold, err := holdClientTree(o, m.TreeKey, transports)
			if err != nil {
				return err
			}
			o.hold = hold
		}
		if err := streamMessage(control, departure.message()); err != nil {
			return err
		}
		departure.detachSent()
		if unconfirmed {
			notice(termui.Warning, "Input delivery unconfirmed; detaching.")
		}
		return nil
	}

	var openingInput []byte // Non-nil while the console shortcut waits for the writer.
	queueKeys := func(batch []term.KeyEvent) error {
		if len(batch) == 0 {
			return nil
		}
		// A detach, new shell or console shortcut ends the batch.
		last := batch[len(batch)-1]
		if last.Action == term.KeyDetach {
			if transition.queueDetach(inputQueue, batch[:len(batch)-1], clientDeparture{}) {
				return display.reset()
			}
		} else if inputQueue.offer(batch, nil) {
			switch last.Action {
			case term.KeyConsole:
				openingInput = append([]byte{}, last.Data...)
			case term.KeyNew:
				pending.kind = "sh_child"
			}
			return display.input(batch, keys.InPaste())
		}
		return errors.New("terminal input stalled; closing connection; reconnect to check the shell")
	}
	detachFromConsole := func(request detachRequest) error {
		if !transition.queueDetach(inputQueue, nil, clientDeparture{ttl: time.Duration(request.TTLNanos)}) {
			console.show("Terminal input queue is busy. Try again.")
			return nil
		}
		return closeConsole()
	}
	startChild := func(pin bool) error {
		*pending = clientReply{kind: "sh_child", timeout: time.After(30 * time.Second)}
		return streamMessage(control, startChild{Header{Type: "sh_child"}, pin})
	}
	transport := o.reusable
	requestShellTargets := func(purpose, ref string) {
		q := targetQuery{Current: m.Session.Instance, Ref: ref, List: purpose == consoleTargetLookup, Parent: purpose == consoleParentLookup, NativeTargets: o.local && !o.routed}
		pending.start(ctx, purpose, func(ctx context.Context, r *lookupResult) error {
			return callShellRPC(ctx, transport, "Shell.Targets", q, &r.targetReply)
		})
	}
	releaseOwnedTransport := func() {
		if t := o.reusable; t != nil && t.owner == m.Session.Instance {
			t.owner = 0
			transports.release(t)
		}
	}
	requestConsoleInventory := func(name string) {
		q := consoleQuery{Current: m.Session.Instance, Name: name, Color: color, Cols: uint16(cols)}
		pending.start(ctx, "inventory", func(ctx context.Context, r *lookupResult) error {
			return callShellRPC(ctx, transport, "Shell.Console", q, &r.output)
		})
	}
	leaveConsole := func() error {
		if pending.done != nil {
			pending.take()
		}
		redraw := display.modes.ConsoleNeedsRedraw()
		if err := closeConsole(); err != nil {
			return err
		}
		if redraw {
			return streamMessage(control, Header{Type: "redraw"})
		}
		return nil
	}
	interrupt := func() error {
		if err := display.reset(); err != nil {
			return err
		}
		if target, switching := transition.pendingSwitch(); switching {
			if target != nil && target.handoffDone != nil {
				_ = target.handoffDone(ctx, context.Canceled)
			}
			if !transition.returnToSource(inputQueue, o) {
				return errors.New("terminal input queue is busy")
			}
			notice(termui.Info, "Cancelled; returning to "+m.Session.Instance.String()+".")
		} else if !departure.active() && !inputQueue.offer([]term.KeyEvent{{Data: []byte{3}}}, nil) {
			return errors.New("terminal input queue is busy")
		}
		return nil
	}
	// A remote frame proves the attachment was seen. Sample it off the terminal I/O path.
	var heartbeatTicks <-chan time.Time
	if heartbeat {
		pulse := time.NewTicker(heartbeatInterval)
		context.AfterFunc(ctx, pulse.Stop)
		heartbeatTicks = pulse.C
	}
	for {
		if next := display.echo.Deadline(); next != echoDeadline {
			echoDeadline = next
			echoWake = nil
			if !next.IsZero() {
				echoWake = time.After(time.Until(next))
			}
		}
		select {
		case <-heartbeatTicks:
			if err := streamMessage(control, Header{Type: "pulse"}); err != nil {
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
		case <-keyTimer.C:
			batch := keys.FlushPending()
			if transition.idle() {
				if err := queueKeys(batch); err != nil {
					return 255, err
				}
			}
		case <-pending.timeout:
			pending.take()
			notice(termui.Warning, "Session lookup timed out; staying here.")
		case reply := <-pending.done:
			purpose := pending.take().kind
			if reply.err != nil {
				notice(termui.Warning, cleanText(reply.err.Error()))
				continue
			}
			if purpose == "inventory" {
				if console != nil {
					console.show(consoleInventoryBody(reply.output, rows))
				}
				continue
			}
			if err := validateShellTargets(reply.Targets); err != nil {
				return 255, err
			}
			if purpose == consoleTargetLookup {
				if console != nil {
					console.targets = reply.Targets
					if reply.Directory != "" {
						if o.local {
							c.localDirectory = reply.Directory
						}
						console.editor.SetStatusLine(reply.Directory, console.hostname)
					}
					console.show("")
				}
				continue
			}
			if purpose == consoleParentLookup {
				if len(reply.Targets) != 0 && reply.Targets[0].Instance != parentID {
					console.show("Ambiguous task ID. Use the full task ID to return to the parent.")
				} else if err := detachFromConsole(detachRequest{Header: Header{Type: "detach"}}); err != nil {
					return 255, err
				}
				continue
			}
			if len(reply.Targets) == 0 {
				notice(termui.Info, "No detached session on this host.")
				continue
			}
			if err := closeConsole(); err != nil {
				return 1, err
			}
			if !transition.switchTo(inputQueue, selectedShellSwitch(o, reply.Targets[0])) {
				notice(termui.Warning, "terminal input queue is busy")
				if err := streamMessage(control, Header{Type: "redraw"}); err != nil {
					return 255, err
				}
			}
		case offset := <-departure.inputOffset:
			if err := streamMessage(control, transition.inputBarrier(offset)); err != nil {
				return 255, err
			}
		case <-departure.replyDeadline:
			if departure.sent {
				return 255, errors.New("detach response timed out; shell preservation is unconfirmed")
			}
			if err := sendDetach(true); err != nil {
				return 255, err
			}
		case <-resize:
			c, r, e := xterm.GetSize(int(os.Stdout.Fd()))
			if e == nil && (c != cols || r != rows) {
				cols, rows = c, r
				if err := display.resize(cols); err != nil {
					return 1, err
				}
				if console != nil {
					console.editor.Resize(cols, rows)
				}
				if err = streamMessage(control, resizeTerminal{Header{Type: "resize"}, ptySize{Cols: max(c, 1), Rows: max(r, 1)}}); err != nil {
					return 255, err
				}
			}
		case now := <-echoWake:
			if err := display.tick(now); err != nil {
				return 1, err
			}

		case e := <-events:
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
					command, ok := console.readCommand(*e.console.Line)
					if !ok {
						break
					}
					switch command.command {
					case "pslist", "list":
						requestConsoleInventory(command.command)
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
					case "shell", "screen":
						if command.task.scope != taskLocal || command.startupDirectory != "" || len(command.values) != 0 {
							console.show("Usage: " + command.command)
							break
						}
						if err := closeConsole(); err != nil {
							return 1, err
						}
						if err := startChild(command.command == "screen"); err != nil {
							return 255, err
						}
					case "attach":
						ref := command.task.ref
						if ref != "" && ref == parentID.String() {
							if err := detachFromConsole(detachRequest{Header: Header{Type: "detach"}}); err != nil {
								return 255, err
							}
							break
						}
						lookup := consoleAttachLookup
						if isTaskIDPrefix(ref) && strings.HasPrefix(parentID.String(), ref) {
							lookup = consoleParentLookup
						}
						requestShellTargets(lookup, ref)
					}
				}
				continue
			}
			if e.keyAction != term.KeyNone {
				var keyErr error
				if !departure.sent {
					switch e.keyAction {
					case term.KeyNew:
						if pending.kind == "sh_child" {
							keyErr = startChild(false)
						}
					case term.KeyAttach:
						if transition.idle() {
							requestShellTargets(consoleAttachLookup, "")
						}
					case term.KeyConsole:
						if !transition.idle() {
							openingInput = nil
							break
						}
						if keyErr = display.modes.BeginConsole(terminalOutput); keyErr != nil {
							break
						}
						hostname := o.HostInfo.Hostname
						if o.local {
							hostname = localHostname()
						}
						console = openCommandConsole(ctx, emit, hostname, "", cols, rows, color, true)
						if len(openingInput) > 0 && !console.editor.TryInput(openingInput) {
							keyErr = leaveConsole()
						}
						openingInput = nil
						if keyErr == nil && console != nil {
							requestShellTargets(consoleTargetLookup, "")
						}
					case term.KeyRedraw:
						keyErr = streamMessage(control, Header{Type: "redraw"})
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
					transition.inputClosed = true
					if !departure.active() {
						_ = control.SetReadDeadline(time.Now().Add(terminalCloseGrace))
					} else if !departure.sent {
						if err := sendDetach(true); err != nil {
							return 255, err
						}
					}
					continue
				}
				if !e.transportLost {
					return 1, fmt.Errorf("read terminal input: %w", e.err)
				}
				return 255, fmt.Errorf("connection lost; reconnect to check the shell: %w", e.err)
			} else if e.output != nil {
				output := e.output[:e.outputLen]
				if departure.sent {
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
				if openingInput != nil {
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
				_, switching := transition.pendingSwitch()
				if !switching && !transition.idle() {
					continue
				}
				// Track paste boundaries during handoff so pasted Ctrl+C cannot cancel it.
				keys.Bypass = o.noEscape && !switching
				batch := keys.Feed(e.input)
				if keys.Pending() {
					keyTimer.Reset(50 * time.Millisecond)
				} else {
					keyTimer.Stop()
				}
				if switching {
					if keys.Interrupted {
						if err := interrupt(); err != nil {
							return 1, err
						}
					}
					continue
				}
				if err := queueKeys(batch); err != nil {
					return 255, err
				}
			} else if e.m != nil {
				switch e.m.Type {
				case "input_drained":
					if departure.inputDrained() {
						if err := sendDetach(false); err != nil {
							return 255, err
						}
					}
				case "sh_child_error", "shell_route":
					if pending.kind == "sh_child" {
						pending.take()
					}
					if e.m.Type == "sh_child_error" {
						notice(termui.Warning, cleanText(e.m.Error))
						continue
					}
					var reply routeOffer
					if err := e.m.decode(&reply); err != nil {
						return 255, err
					}
					if next := routedShellSwitch(o, &reply); next != nil && (console != nil || !transition.switchTo(inputQueue, next)) {
						go next.handoffDone(ctx, errors.New("client is switching sessions; try again"))
					}
				case "pin_failed":
					if departure.sent {
						*departure = clientDeparture{}
						if transition.inputClosed {
							_ = control.SetReadDeadline(time.Now().Add(terminalCloseGrace))
						}
					}
					notice(termui.Warning, cleanText(e.m.Error))
				case "detach_requested":
					if err := closeConsole(); err != nil {
						return 1, err
					}
					if transition.daemonDetach() {
						if err := sendDetach(false); err != nil {
							return 255, err
						}
					}
				case "detached":
					var reply detachNoticeFrame
					if err := e.m.decode(&reply); err != nil {
						return 255, err
					}
					_ = streamMessage(control, Header{Type: "bye"})
					end.next = departure.detached(o)
					if end.next != nil {
						return 0, nil
					}
					releaseOwnedTransport()
					end.title, end.detail = detachNotice(o, m.Session, localConsole, reply.PinUntil)
					return 0, nil
				case "exit":
					releaseOwnedTransport()
					end.exit = e.exit
					return e.exit.Code, nil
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

func shellDisplayEndpoint(o options) string {
	selector := cmp.Or(o.instance.String(), o.selectedID.String(), o.session)
	if o.local {
		return localEndpointPrefix + selector
	}
	return transportio.FormatEndpoint(o.host, selector)
}

func detachNotice(o options, shell Shell, localConsole bool, until time.Time) (string, string) {
	title := "Detached from " + cleanText(shellDisplayEndpoint(o)) + " (" + retentionDetail(shell.Pinned, until) + ")"
	if shell.Owner != 0 {
		return title, "In the parent shell, press Ctrl+B s and enter attach " + shell.Instance.String()
	}
	if localConsole {
		return title, "Resume here with attach " + shell.Instance.String()
	}
	return title, "Resume with " + cleanText(reconnectCommand(o))
}

func reconnectCommand(o options) string {
	quote := func(s string) string {
		if s != "" && strings.IndexFunc(s, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%_+=:,./-", r))
		}) < 0 {
			return s
		}
		if runtime.GOOS == "windows" {
			return "'" + strings.ReplaceAll(s, "'", "''") + "'"
		}
		return sys.QuotePOSIX(s)
	}
	id := o.instance
	if o.local {
		id = cmp.Or(o.selectedID, id)
	}
	args := append([]string{"ssho", "attach", cmp.Or(id.String(), o.session)}, o.ssh...)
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
