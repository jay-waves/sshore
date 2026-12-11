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
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
	bolt "go.etcd.io/bbolt"
)

// The reader remains with the lease stream when a handshake switches to raw I/O.
type clientStream struct {
	bufferedConn
	closeStream func()
	stop        func() bool
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (s bufferedConn) Read(b []byte) (int, error)           { return s.reader.Read(b) }
func (s bufferedConn) WriteTo(w io.Writer) (int64, error)   { return s.reader.WriteTo(w) }
func (s bufferedConn) ReadSlice(delim byte) ([]byte, error) { return s.reader.ReadSlice(delim) }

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
	owner   TaskID
}

func (ts clientTransports) releaseUnreferenced(keepShells bool) {
	for t, keep := range ts {
		if keep || keepShells && t.owner != 0 {
			ts[t] = false
			continue
		}
		delete(ts, t)
		if t.close != nil {
			t.close()
		}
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
	stream, err := t.open(ctx, o.instance.String())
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

func openReusableTransport(ctx context.Context, connection *clientTransport, uid TaskID) (net.Conn, error) {
	c, err := connection.open(ctx, uid.String())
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
	if o.wslDistribution != "" || registeredWSL(o.host) {
		if o.wslDistribution == "" {
			o.wslDistribution = o.host
		}
		stream, err = openWSLShellTransport(ctx, o, transports)
		if err == nil || !canPlainRemoteShell(*o) || !plainShellCause(err) {
			return stream, err
		}
		return nil, errPlainRemoteShell
	}
	stream, err = openRemoteShellTransport(ctx, o, transports, nil, nil)
	if err == nil || !canPlainRemoteShell(*o) || !plainShellCause(err) {
		return stream, err
	}
	return nil, errPlainRemoteShell
}

func openHostedTransport(ctx context.Context, o options) (net.Conn, error) {
	setup, err := resolveHostedShell(o.session, o.instance.String())
	if err != nil {
		return nil, err
	}
	if setup.Target.Instance == 0 {
		return nil, fmt.Errorf("shell instance changed; refresh with ssho pslist")
	}
	return dialLocalSessionContext(ctx, setup.Daemon, setup.Target.Instance.String(), time.Now().Add(time.Second))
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
	o.selectedID, o.session, o.instance = setup.Target.Instance, setup.Target.Name, setup.Target.Instance
	open := func(ctx context.Context, uid string) (net.Conn, error) {
		c, err := dialLocalSessionContext(ctx, setup.Daemon, uid, time.Now().Add(5*time.Second))
		if err == nil {
			_ = c.SetDeadline(time.Time{})
		}
		return c, err
	}
	stop, _, err := claimShellOwner(context.Background(), func() (net.Conn, error) {
		return open(ctx, setup.Target.Instance.String())
	}, setup.Target.Instance.String())
	if err != nil {
		return nil, err
	}
	return transports.openTaskStream(ctx, o, clientTransport{open: open, close: stop})
}

type sessionSwitch struct {
	from options
	to   options
}

func runClient(o options) (int, error) {
	dir, _ := os.Getwd()
	console := &clientConsole{localDirectory: dir}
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
			o.auditCommand, attached.auditCommand = "", ""
			current, menu = attached, nil
			if returnEnd != nil {
				sessionNotice(termui.Info, formatSessionEnd(*returnEnd, returnSource, shellDisplayEndpoint(attached)), "")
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
				parentID = cmp.Or(parent.selectedID, parent.instance).String()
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
			sessionNotice(termui.Info, formatSessionEnd(ended, current, "calling terminal"), "")
			return code, err
		}
		if next := ended.next; next != nil {
			if next.to.recovering {
				returning = true
			} else {
				pending = next
			}
			o = next.to
			continue
		}
		if approval := ended.approval; approval != nil {
			err := executeLocalApproval(approval.request)
			approval.request.succeeded = err == nil
			if err != nil {
				for line := range strings.SplitSeq(err.Error(), "\n") {
					logutil.New(os.Stderr).Warn(cleanText(line))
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
				sessionNotice(termui.Warning, "Reconnect stopped. Open the parent shell's command console with Ctrl+B s, then run the attach command.", "attach "+o.instance.String())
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
				sessionNotice(termui.Info, formatSessionEnd(*returnEnd, returnSource, ""), "")
				returnEnd = nil
			}
			problem := fmt.Sprintf("Could not return to %s: %s", cleanText(shellDisplayEndpoint(o)), cleanText(err.Error()))
			logutil.New(os.Stderr).Warn(problem)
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
			logutil.New(os.Stderr).Warn(fmt.Sprintf("Target unavailable; restoring %s.%s", cleanText(target.session), reason))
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
					sessionNotice(termui.Info, formatSessionEnd(ended, current, "calling terminal"), "")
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
				logutil.New(os.Stderr).Warn(cleanText(err.Error()))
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
		r.Instance = 0
		applyConnectionOptions(o, *r)
		return nil
	}
	if o.host == "" {
		return usage("no recent connection; use ssho attach HOST or ssho shell HOST")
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
		o.selectedID = r.Instance
	}
	if o.instance == 0 && (o.session == "" || o.session == r.Session) {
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

func rememberRemoteAttachment(o options, m message) error {
	direct := directShellOptions(o)
	record, err := connectionFromOptions(direct)
	if err != nil {
		return err
	}
	if err := validateShellHistoryConnection(record); err != nil {
		return err
	}
	return updateHistory(func(tx *bolt.Tx) error {
		if err := removeRecentDetach(tx, TaskRef{Host: o.host, ID: o.instance}); err != nil {
			return err
		}
		if err := promoteRecent(tx, connectionBucket, record, func(previous recentConnection) bool {
			return previous.Host == record.Host
		}); err != nil {
			return err
		}
		return saveObservedShell(tx, observedShell{
			Route:    &directSSHRoute{Directory: record.Directory, SSH: record.SSH},
			HostInfo: o.hostInfo, Host: o.host, Name: o.session, Instance: o.instance,
			Owner: m.Owner, Shell: m.Shell, Program: m.Program, State: taskActive,
			Pinned: m.Pinned, PinUntil: m.PinUntil, SeenAt: time.Now(),
		})
	})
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
	target.instance, target.selectedID = selected.Instance, selected.Instance
	target.hosted = o.local && selected.Hosted
	target.argv = nil
	return &sessionSwitch{to: target}
}

func routedShellSwitch(parent options, offer *message) *sessionSwitch {
	if validOptionalSession(offer.Name) != nil || offer.Instance == 0 || len(offer.Token) != 64 || len(offer.HandoffToken) != 64 {
		return nil
	}
	if offer.Action != "sh" && offer.Action != "attach" {
		return nil
	}
	token, handoff := offer.Token, offer.HandoffToken
	target := options{
		command: offer.Action, host: parent.host, hostInfo: parent.hostInfo, session: offer.Name, instance: offer.Instance,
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
		target.routeParent, target.routeToken = &parent, token
	}
	return &sessionSwitch{to: target}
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
	o.session, o.selectedID, o.instance, o.hosted = target.Name, target.Ref.ID, target.instance(), target.Hosted
	return nil
}
