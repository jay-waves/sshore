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
	"slices"
	"sync"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/term"
	"github.com/jay-waves/sshore/internal/termui"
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

func openReusableTransport(ctx context.Context, connection *clientTransport, uid TaskID) (net.Conn, error) {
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
			retryDelay = min(max(reconnectDelay, 2*retryDelay), 16*reconnectDelay)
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
	direct := directShellOptions(o)
	record := Connection{Host: o.host, SSH: transportio.RouteArgs(direct.ssh)}
	if len(record.SSH) > 0 {
		record.Directory = direct.sshDirectory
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

func directShellOptions(o options) options {
	root := &o
	for root.routeParent != nil {
		root = root.routeParent
	}
	o.routeParent, o.routeToken = nil, ""
	o.ssh, o.sshDirectory, o.environment = root.ssh, root.sshDirectory, root.environment
	return o
}

func exchange[T any](c io.ReadWriter, request any) (T, error) {
	if err := writeControlJSON(c, request); err != nil {
		var zero T
		return zero, err
	}
	return receive[T](c)
}

func selectedShellSwitch(o options, selected Shell) *sessionSwitch {
	target := directShellOptions(o)
	target.command, target.session = "attach", selected.Instance.String()
	target.instance, target.selectedID = selected.Instance, selected.Instance
	target.hosted = o.local && selected.Hosted
	target.argv = nil
	return &sessionSwitch{to: target}
}

func routedShellSwitch(parent options, offer *routeOffer) *sessionSwitch {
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
		target.routeParent, target.routeToken = &parent, token
	}
	return &sessionSwitch{to: target}
}

func confirmShellRoute(ctx context.Context, parent options, token, handoffToken string, result error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req := routeConfirmation{Instance: parent.instance, Token: token, HandoffToken: handoffToken}
	if result != nil {
		req.Error = cleanText(result.Error())
	}
	return shellRPC(ctx, parent.reusable, "Shell.Confirm", req, &struct{}{})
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
