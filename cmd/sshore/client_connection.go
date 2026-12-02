package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/tmux"
	bolt "go.etcd.io/bbolt"
	xterm "golang.org/x/term"
)

// The reader remains with the lease stream when a handshake switches to raw I/O.
type clientStream struct {
	bufferedConn
	closeStream func()
	stop        func() bool
}

func ownClientTransport(ctx context.Context, stream net.Conn, cleanup func()) *clientStream {
	closeStream := sync.OnceFunc(func() {
		_ = stream.Close()
		if cleanup != nil {
			cleanup()
		}
	})
	buffered, ok := stream.(bufferedConn)
	if !ok {
		buffered = bufferedConn{stream, bufio.NewReader(stream)}
	}
	return &clientStream{bufferedConn: buffered, closeStream: closeStream, stop: context.AfterFunc(ctx, closeStream)}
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
	review  *requestRecord
	treeKey string
	open    func(context.Context, string) (net.Conn, error)
	close   func()
	abort   func()
	owner   string
}

func (ts clientTransports) releaseUnreferenced(keepShells bool) {
	for t, keep := range ts {
		if keep || keepShells && t.owner != "" {
			ts[t] = false
			continue
		}
		delete(ts, t)
		t.close()
	}
}

// A routed target may still need its ancestor's authenticated transport.
func (ts clientTransports) retainRoute(o *options) {
	for ; o != nil; o = o.routeParent {
		if _, held := ts[o.hold]; held {
			ts[o.hold] = true
		}
		if _, owned := ts[o.reusable]; owned {
			ts[o.reusable] = true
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
	if o.command == "sh" && o.parent == "" {
		t.owner = o.instance
	}
	o.reusable = &t
	ts[&t] = false
	return ownClientTransport(ctx, stream, nil), nil
}

func openReusableTransport(ctx context.Context, connection *clientTransport, uid string) (net.Conn, error) {
	c, err := connection.open(ctx, uid)
	if err != nil {
		return nil, err
	}
	return ownClientTransport(ctx, c, nil), nil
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
	reply, err := exchangeRouteRequest(stream, message{Type: "terminal_open", Compression: codec})
	if err != nil {
		return stream, "", err
	}
	if err = checkPeerVersion(reply.SoftwareVersion, "terminal endpoint"); err != nil {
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

func holdClientTree(o options, key string, transports clientTransports, review *requestRecord) (*clientTransport, error) {
	o.command = "attach"
	ctx, cancel := context.WithCancel(context.Background())
	timeout := time.AfterFunc(requestTimeout, cancel)
	defer timeout.Stop()
	c, err := openClientTransportContext(ctx, &o, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	request := message{Type: "tree_hold", TreeKey: key}
	if review != nil {
		request.ApprovalID = review.ID
	}
	reply, err := exchangeRouteRequest(c, request)
	if err != nil || reply.Type != "tree_held" {
		cancel()
		c.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("reserve shell tree: %s", reply.Error)
	}
	lease := &clientTransport{treeKey: key, review: review, close: func() { c.Close(); cancel() }}
	if review != nil {
		scope, ended := context.WithCancelCause(ctx)
		review.scope = scope
		go func() {
			_, _ = readMessage(c)
			ended(errors.New("approval request ended"))
		}()
	}
	transports[lease] = false
	return lease, nil
}

func openClientTransportContext(ctx context.Context, o *options, transports clientTransports) (stream net.Conn, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	if o.reusable != nil {
		warnUnusedRouteForwarding(o)
		return openReusableTransport(ctx, o.reusable, o.instance)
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
	return openRemoteShellTransport(ctx, o, transports, nil, nil)
}

func openLocalTask(ctx context.Context, o *options, transports clientTransports) (net.Conn, error) {
	if o.command != "sh" {
		c, uid, err := openNativeShell(ctx, o.session, o.taskIdentity)
		if err != nil {
			return nil, err
		}
		o.taskIdentity, o.instance = taskKey(uid), uid
		_ = c.SetDeadline(time.Time{})
		return ownClientTransport(ctx, c, nil), nil
	}

	record, err := startLocalSessionContext(ctx, *o)
	if err != nil {
		return nil, err
	}
	if o.taskIdentity != "" && o.taskIdentity != record.identity() {
		return nil, fmt.Errorf("local task changed; refresh with sshore list")
	}
	o.taskIdentity, o.session, o.instance = record.identity(), record.Name, record.UID
	open := func(ctx context.Context, uid string) (net.Conn, error) {
		task := record
		task.UID = uid
		c, err := dialLocalSessionContext(ctx, task, time.Now().Add(5*time.Second))
		if err == nil {
			_ = c.SetDeadline(time.Time{})
		}
		return c, err
	}
	if o.parent != "" {
		c, err := open(ctx, record.UID)
		if err != nil {
			return nil, err
		}
		return ownClientTransport(ctx, c, nil), nil
	}
	stop, _, err := claimShellOwner(context.Background(), func() (net.Conn, error) { return open(ctx, record.UID) }, record.UID, false)
	if err != nil {
		return nil, err
	}
	return transports.openTaskStream(ctx, o, clientTransport{open: open, close: stop})
}

type sessionSwitch struct {
	from options
	to   options
}

func (s *sessionSwitch) Error() string { return "switch session" }

func runClient(o options) (int, error) {
	dir, _ := os.Getwd()
	console := &clientConsole{localDirectory: dir, clientLocation: currentAccountLocation()}
	transports := make(clientTransports)
	defer transports.releaseUnreferenced(false)
	// Keep the frontend alive while an attempt unwinds and restores its parent.
	// Each attempt routes interrupts according to its connection phase.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	var parents []options
	var pending *sessionSwitch
	var currentEndpoint string
	var menu *options
	var current options
	var browser clientFileBrowser
	var returnEnd *sessionEnd
	var returnSource options
	returning := false
	lastExit := 0
	var retryDelay time.Duration
	prune := func(current *options) {
		transports.retainRoute(current)
		if pending != nil {
			transports.retainRoute(&pending.from)
		}
		for i := range parents {
			transports.retainRoute(&parents[i])
		}
		transports.releaseUnreferenced(true)
	}
	for {
		prune(&o)
		var ended sessionEnd
		code, err := runClientOnce(o, transports, console, &ended, retryDelay, signals, func(attached options) (from, parentID string) {
			retryDelay = 0
			current, menu = attached, nil
			if returnEnd != nil {
				fmt.Fprintln(os.Stderr, formatSessionEnd(*returnEnd, returnSource, shellDisplayEndpoint(attached)))
				returnEnd = nil
			}
			from = currentEndpoint
			currentEndpoint = shellDisplayEndpoint(current)
			if from == currentEndpoint {
				from = ""
			}
			o.handoffDone = nil
			returning = false
			if pending != nil {
				parents = append(parents, pending.from)
				pending = nil
			}
			if len(parents) != 0 {
				parent := parents[len(parents)-1]
				parentID = cmp.Or(canonicalTaskUID(parent.taskIdentity), parent.instance)
			}
			prune(&current)
			return from, parentID
		})
		if o.redirectedPTY {
			return code, err
		}
		if o.handoffDone != nil && pending == nil {
			_ = o.handoffDone(context.Background(), err)
			o.handoffDone = nil
		}
		if ended.localDaemonShutdown {
			fmt.Fprintln(os.Stderr, formatSessionEnd(ended, current, "calling terminal"))
			return code, err
		}
		if next, ok := errors.AsType[*sessionSwitch](err); ok {
			if next.to.recovering {
				returning = true
			} else {
				pending = next
			}
			o = next.to
			continue
		}
		if approval, ok := errors.AsType[*localApproval](err); ok {
			err := executeLocalApproval(approval.request, &browser)
			approval.request.succeeded = err == nil
			if err != nil {
				for line := range strings.SplitSeq(err.Error(), "\n") {
					termui.Log(os.Stderr, "", termui.Warning, "[sshore] %s\n", cleanText(line))
				}
			}
			returning = true
			o = approval.source
			o.command, o.recovering = "attach", true
			continue
		}
		if returning && o.pin && !o.local && o.hold != nil && o.hold.review != nil && transportio.IsConnectionLoss(err) {
			// A lost review resumes only the pinned shell. Its grant belonged to the old reservation.
			ended.reconnect = true
		}
		if ended.reconnect {
			o = current
			o.command, o.argv, o.recovering = "attach", nil, false
			o.reconnecting = true
			route := directShellOptions(o)
			o.ssh, o.sshDirectory, o.environment = route.ssh, route.sshDirectory, route.environment
			if stale := o.reusable; stale != nil {
				stale.close()
				delete(transports, stale)
				for i := range parents {
					if parents[i].reusable == stale {
						route := directShellOptions(parents[i])
						parents[i].ssh, parents[i].sshDirectory, parents[i].environment = route.ssh, route.sshDirectory, route.environment
						parents[i].reusable = nil
						parents[i].reconnecting = true
						if hold := parents[i].hold; hold != nil {
							hold.close()
							delete(transports, hold)
							parents[i].hold = nil
						}
					}
				}
				o.reusable = nil
			}
		}
		if ended.reconnect || retryDelay > 0 && (transportio.IsConnectionLoss(err) || errors.Is(err, errShellAlreadyAttached)) {
			retryDelay = min(max(time.Second, 2*retryDelay), 16*time.Second)
			continue
		}
		if retryDelay > 0 && err != nil {
			switch _, parentRequired := errors.AsType[shellParentRequiredError](err); {
			case errors.Is(err, context.Canceled):
				sessionNotice(termui.Info, "Reconnect canceled.", cleanText(reconnectCommand(o)))
			case parentRequired:
				sessionNotice(termui.Warning, "Reconnect stopped. Open the parent shell's command console with Ctrl+B s, then run the attach command.", "attach "+o.instance)
			default:
				sessionNotice(termui.Warning, "Reconnect stopped.", cleanText(reconnectCommand(o)))
			}
		}
		retryDelay = 0
		if !returning {
			lastExit = code
		}
		if returning && err != nil {
			if returnEnd != nil {
				fmt.Fprintln(os.Stderr, formatSessionEnd(*returnEnd, returnSource, ""))
				returnEnd = nil
			}
			problem := fmt.Sprintf("Could not return to %s: %s", cleanText(o.session), cleanText(err.Error()))
			termui.Log(os.Stderr, "", termui.Warning, "[sshore] %s\n", problem)
			if len(parents) == 0 && o.local {
				menu = &o
			}
		}
		var target options
		switch {
		case pending != nil:
			target = pending.from
			pending = nil
			// Release the launcher after its terminal is restored so its error
			// and subsequent shell output reach the user.
			if report := o.handoffDone; report != nil {
				target.handoffDone = func(ctx context.Context, _ error) error { return report(ctx, err) }
			}
			reason := ""
			if err != nil {
				reason = " " + cleanText(err.Error())
			}
			termui.Log(os.Stderr, "", termui.Warning, "[sshore] Target unavailable; restoring %s.%s\n", cleanText(target.session), reason)
		case len(parents) == 0:
			if err != nil && menu == nil {
				return code, err
			}
			problem := ""
			if err != nil {
				problem, current = err.Error(), *menu
			}
			if !current.local || len(o.argv) != 0 && ended.exit {
				if ended.exit {
					fmt.Fprintln(os.Stderr, formatSessionEnd(ended, current, "calling terminal"))
				}
				return code, err
			}
			next, menuErr := runRootConsole(current, console, problem, ended, signals)
			if menuErr != nil {
				return 1, menuErr
			}
			if next == nil {
				return lastExit, nil
			}
			menu = &current
			o, returning = *next, false
			continue
		default:
			last := len(parents) - 1
			target = parents[last]
			parents = slices.Delete(parents, last, last+1)
			if ended.exit {
				returnEnd, returnSource = &ended, current
			}
			if err != nil && !returning {
				termui.Log(os.Stderr, "", termui.Warning, "[sshore] %s\n", cleanText(err.Error()))
			}
		}
		returning = true
		o = target
		o.command, o.recovering = "attach", true
	}
}

func applyRecentConnection(o *options) error {
	connection, err := selectRecentConnection(o.host)
	if err != nil {
		return err
	}
	if r := connection; r != nil {
		o.host = r.Host
		// The history supplies only transport configuration. The authenticated
		// target resolves the supplied selector and confirms the actual instance.
		r.Instance = ""
		applyConnectionOptions(o, *r)
		return nil
	}
	if o.host == "" {
		return usage("no recent connection; use sshore attach HOST or sshore shell HOST")
	}
	return nil
}

func selectRecentConnection(host string) (*recentConnection, error) {
	records, err := accountHistoryRows(connectionBucket, validateShellHistoryConnection)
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

func connectionFromOptions(o options) (recentConnection, error) {
	var record recentConnection
	var cwd string
	dst := &record
	for depth, src := 0, &o; src != nil; depth, src = depth+1, src.routeParent {
		if depth >= maxConnectionHops {
			return recentConnection{}, fmt.Errorf("too many connection hops")
		}
		// Remember options that establish the route.
		ssh := transportio.RouteArgs(src.ssh)
		directory := src.sshDirectory
		if len(ssh) == 0 {
			directory = ""
		} else if directory == "" {
			if cwd == "" {
				var err error
				cwd, err = os.Getwd()
				if err != nil {
					return recentConnection{}, err
				}
			}
			directory = cwd
		}
		*dst = recentConnection{
			Hosted: src.hosted && src.routeParent == nil, Directory: directory, Host: src.host, Session: src.session,
			SSH: ssh, Instance: src.instance,
		}
		if src.routeParent != nil {
			dst.Parent, dst.RouteToken = new(recentConnection), src.routeToken
		}
		dst = dst.Parent
	}
	if record.Parent != nil {
		if err := validateRecentConnection(record); err != nil {
			return recentConnection{}, err
		}
	}
	return record, nil
}

func applyConnectionOptions(o *options, r recentConnection) {
	if r.Hosted {
		o.local, o.hosted = true, true
		o.taskIdentity = taskKey(r.Instance)
	}
	if o.instance == "" && (o.session == "" || o.session == r.Session) {
		o.instance = r.Instance
	}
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

func rememberRemoteAttachment(tx *bolt.Tx, o options, row participatingShell) error {
	direct := directShellOptions(o)
	if direct.local {
		return observeParticipation(tx, row)
	}
	record, err := connectionFromOptions(direct)
	if err != nil {
		return err
	}
	if err := validateShellHistoryConnection(record); err != nil {
		return err
	}
	row.Route = &directSSHRoute{SSH: record.SSH, Directory: record.Directory}
	if err := promoteRecent(tx, connectionBucket, record, func(previous recentConnection) bool {
		return previous.Host == record.Host
	}); err != nil {
		return err
	}
	return observeParticipation(tx, row)
}

func directShellOptions(o options) options {
	root := &o
	for root.routeParent != nil {
		root = root.routeParent
	}
	o.routeParent, o.routeToken = nil, ""
	o.ssh, o.sshDirectory, o.environment = root.ssh, root.sshDirectory, root.environment
	return o
}

func exchangeRouteRequest(c io.ReadWriter, request message) (message, error) {
	request.SoftwareVersion = version
	if err := writeMessage(c, request); err != nil {
		return message{}, err
	}
	return readMessage(c)
}

func selectedShellSwitch(o options, selected sessionTarget) *sessionSwitch {
	target := directShellOptions(o)
	target.command, target.session = "attach", selected.Name
	target.instance, target.taskIdentity = selected.Instance, taskKey(selected.Instance)
	target.hosted = o.local && selected.Hosted
	target.argv = nil
	return &sessionSwitch{to: target}
}

func routedShellSwitch(parent options, offer *message) *sessionSwitch {
	if parent.local && !parent.hosted || !validTaskUID(offer.Instance) || len(offer.Token) != 64 || len(offer.HandoffToken) != 64 {
		return nil
	}
	var command string
	switch offer.Action {
	case "local":
		command = "sh"
	case "attach":
		command = "attach"
	default:
		return nil
	}
	token, handoff := offer.Token, offer.HandoffToken
	return &sessionSwitch{to: options{
		command: command, host: parent.host, hostInfo: parent.hostInfo, session: offer.Name, instance: offer.Instance,
		local: parent.local, hosted: parent.hosted, reusable: parent.reusable,
		argv: offer.Argv, pin: offer.Pinned, noLogin: offer.NoLogin, noProfile: offer.NoProfile,
		routeParent: &parent, routeToken: token,
		handoffDone: func(ctx context.Context, result error) error {
			return confirmShellRoute(ctx, parent, token, handoff, result)
		},
	}}
}

func confirmShellRoute(ctx context.Context, parent options, token, handoffToken string, result error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	parent.command = "attach"
	c, err := openClientTransportContext(ctx, &parent, nil)
	if err != nil {
		return err
	}
	defer c.Close()
	request := message{Type: "shell_route_confirm", Token: token, HandoffToken: handoffToken, Instance: parent.instance}
	if result != nil {
		request.Error = cleanText(result.Error())
	}
	reply, err := exchangeRouteRequest(c, request)
	if err != nil {
		return err
	}
	if reply.Type != "route_confirmed" {
		return fmt.Errorf("shell confirmation: %s", reply.Error)
	}
	return nil
}

// Only local authenticated control carries this request; terminal output never does.
type clientHandoff struct {
	Shell        shellConfig
	Hosted       bool
	NoEscape     bool
	Directory    string
	Environment  []string
	TaskIdentity string
}

func (h *clientHandoff) options() (options, error) {
	if h == nil {
		return options{}, fmt.Errorf("missing handoff request")
	}
	shell := h.Shell
	if !shell.Local || len(shell.SSH) != 0 {
		return options{}, fmt.Errorf("only same-host shells can switch this terminal")
	}
	if (shell.Command != "sh" && shell.Command != "attach") || !filepath.IsAbs(h.Directory) ||
		shell.Instance != "" && !validTaskUID(shell.Instance) || shell.Name != "" && validSession(shell.Name) != nil {
		return options{}, fmt.Errorf("invalid shell handoff")
	}
	if h.Hosted && (shell.Command != "attach" || !validTaskUID(shell.Instance) || h.TaskIdentity != taskKey(shell.Instance)) {
		return options{}, fmt.Errorf("invalid hosted shell handoff")
	}
	return options{
		command: shell.Command, local: true, host: "local", session: shell.Name,
		argv: shell.Argv, startupDirectory: shell.StartupDirectory, pin: shell.Pin, noLogin: shell.NoLogin, noProfile: shell.NoProfile, noEscape: h.NoEscape,
		sshDirectory: h.Directory, environment: h.Environment, taskIdentity: h.TaskIdentity, instance: shell.Instance, hosted: h.Hosted,
	}, nil
}

func (h *clientHandoff) prepareSwitch(sourceIdentity, token string) (*sessionSwitch, error) {
	target, err := h.options()
	if err != nil {
		return nil, err
	}
	if target.command == "sh" {
		target.parent = canonicalTaskUID(sourceIdentity)
	}
	target.handoffDone = func(_ context.Context, result error) error {
		request := message{Type: "handoff_confirm", Token: token}
		if result != nil {
			request.Error = result.Error()
		}
		reply, err := localRequest(sourceIdentity, request)
		if err != nil {
			return err
		}
		if reply.Type != "handoff_confirmed" {
			return fmt.Errorf("handoff: %s", reply.Error)
		}
		return nil
	}
	return &sessionSwitch{to: target}, nil
}

func handoffLocalClient(o options) (bool, error) {
	identity := os.Getenv("SSHORE_LOCAL_SESSION")
	if identity == "" || (o.command != "sh" && o.command != "attach") || !xterm.IsTerminal(int(os.Stdin.Fd())) || !xterm.IsTerminal(int(os.Stdout.Fd())) {
		return false, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return true, err
	}
	if o.sshDirectory != "" {
		cwd = o.sshDirectory
	}
	h := &clientHandoff{Shell: o.shellConfig(), Hosted: o.hosted, NoEscape: o.noEscape, Directory: cwd, Environment: os.Environ(), TaskIdentity: o.taskIdentity}
	m, err := localRequest(identity, message{Type: "handoff", Handoff: h})
	if err != nil {
		return true, err
	}
	if m.Type != "handoff_accepted" {
		return true, fmt.Errorf("remote handoff: %s", m.Error)
	}
	return true, nil
}

type localHandoff struct {
	token      string
	attachment *attachment // The preparing frontend; nil while awaiting startup.
	reply      chan string // Owned by one phase and cleared on delivery.
}

// The caller holds the shell lock.
func (h *localHandoff) deliver(errorText string) bool {
	if h.reply == nil {
		return false
	}
	h.reply <- errorText
	h.reply = nil
	return true
}

func (s *shellTask) requestHandoff(origin *attachment, h *clientHandoff, deadline time.Time) error {
	if _, err := h.options(); err != nil {
		return err
	}
	prepared := make(chan string, 1)
	var p *attachment
	var pending *localHandoff
	if err := s.session.Inspect(func(state tmux.Snapshot) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		p = s.frontends[state.Active]
		if p == nil || origin != nil && p != origin || s.handoff != nil {
			return errors.New("local frontend unavailable or busy")
		}
		pending = &localHandoff{token: resourceToken(), attachment: p, reply: prepared}
		s.handoff = pending
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		if s.handoff == pending {
			s.handoff = nil
		}
		s.mu.Unlock()
	}()
	if err := p.controlMessage(message{Type: "handoff", Handoff: h, Token: pending.token}); err != nil {
		return err
	}
	select {
	case errorText := <-prepared:
		if errorText != "" {
			return errors.New(errorText)
		}
	case <-p.Done():
		return errors.New("local frontend disconnected")
	case <-time.After(4 * time.Second):
		return errors.New("local frontend handoff timed out")
	}
	started := make(chan string, 1)
	s.mu.Lock()
	pending.attachment, pending.reply = nil, started
	s.mu.Unlock()
	if err := p.controlMessage(message{Type: "handoff_commit", Token: pending.token}); err != nil {
		return err
	}
	select {
	case errorText := <-started:
		if errorText != "" {
			return errors.New(errorText)
		}
		return nil
	case <-s.session.Done():
		return errors.New("parent shell exited")
	case <-time.After(time.Until(deadline)):
		return errors.New("attachment startup timed out")
	}
}

func (s *shellTask) finishHandoff(p *attachment, m message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.handoff; h != nil && h.attachment == p && h.token == m.Token {
		h.deliver(m.Error)
	}
}

func (s *shellTask) confirmHandoff(c net.Conn, m message) error {
	s.mu.Lock()
	pending := s.handoff
	delivered := pending != nil && pending.attachment == nil && pending.token == m.Token && pending.deliver(m.Error)
	s.mu.Unlock()
	if !delivered {
		return writeMessage(c, message{Type: "error", Error: "handoff expired or not committed"})
	}
	return writeMessage(c, message{Type: "handoff_confirmed"})
}

func resolveDetachedAttach(o *options, parent string) error {
	kind := "shell"
	if parent != "" && os.Getenv("SSHORE_SOCKET") != "" {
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
			return fmt.Errorf("no detached local shells; use sshore shell")
		}
		return missingAttachTarget(query.Ref)
	}
	target := rows[0]
	o.session, o.taskIdentity, o.instance, o.hosted = target.Name, target.Identity, target.Instance, target.Hosted
	return nil
}
