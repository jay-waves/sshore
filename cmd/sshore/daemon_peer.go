package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/lesismal/arpc"
)

type peerRoute struct {
	Host, Directory   string
	Args, Environment []string
	Destination       *sshio.Destination
}

type peerRequest[T any] struct {
	Route peerRoute
	Auth  *sshAuthEndpoint
	Body  T
}

type peerInventory struct {
	Daemon    daemonSnapshot
	Resources []resourceView
}

type peerControl struct {
	gate         chan struct{}
	users        int
	idleSince    time.Time
	ssh          *sshio.Client
	closeSSH     func() bool
	rpc          *arpc.Client
	record       daemonRecord
	disconnected chan struct{}
}

type peerControls struct {
	ctx    context.Context
	mu     sync.Mutex
	routes map[[sha256.Size]byte]*peerControl
}

func (p *peerControls) sweep() bool {
	p.mu.Lock()
	var expired []*peerControl
	for key, link := range p.routes {
		if link.users == 0 && time.Since(link.idleSince) >= 30*time.Second {
			expired = append(expired, link)
			delete(p.routes, key)
		}
	}
	retained := len(p.routes) != 0
	p.mu.Unlock()
	for _, link := range expired {
		link.close()
	}
	return retained
}

func (link *peerControl) close() {
	link.dropRPC()
	if link.ssh != nil {
		link.closeSSH()
		link.ssh.Close()
		link.ssh = nil
	}
}

func (link *peerControl) dropRPC() {
	if link.rpc != nil {
		link.rpc.Stop()
		link.rpc = nil
	}
	link.disconnected = nil
}

func (p *peerControls) use(route peerRoute, auth *sshAuthEndpoint, timeout time.Duration, run func(context.Context, *peerControl) error) error {
	encoded, err := json.Marshal(route)
	if err != nil {
		return err
	}
	key := sha256.Sum256(encoded)
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()
	p.mu.Lock()
	link := p.routes[key]
	if link == nil {
		if len(p.routes) >= 64 {
			p.mu.Unlock()
			return errors.New("too many peer control routes")
		}
		link = &peerControl{gate: make(chan struct{}, 1)}
		p.routes[key] = link
	}
	link.users++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		link.users--
		link.idleSince = time.Now()
		p.mu.Unlock()
	}()
	select {
	case link.gate <- struct{}{}:
		defer func() { <-link.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if link.rpc != nil {
		select {
		case <-link.disconnected:
			link.dropRPC()
		default:
		}
	}
	if link.ssh == nil {
		opts := sshio.Options{Host: route.Host, Args: route.Args, Directory: route.Directory,
			Environment: route.Environment, ExpectedDestination: route.Destination}
		opts.Confirm, opts.Secret = auth.callbacks()
		link.ssh, err = sshio.Dial(ctx, withSSHDiagnostics(opts, os.Stderr, auth))
		if err != nil {
			return err
		}
		client := link.ssh
		link.closeSSH = context.AfterFunc(p.ctx, func() { client.Close() })
	}
	if err := link.discover(ctx); err != nil {
		link.close()
		return err
	}
	if link.rpc == nil {
		defer link.close()
	}
	return run(ctx, link)
}

func (link *peerControl) discover(ctx context.Context) error {
	if link.rpc != nil {
		return nil
	}
	record, err := remoteDaemonEndpoint(ctx, link.ssh)
	if err != nil {
		return err
	}
	link.record = record
	if record.UID == "" {
		return nil
	}
	disconnected := make(chan struct{})
	client, err := newDaemonRPCClient(func() (net.Conn, error) {
		return link.ssh.DialTCP(ctx, record.ControlAddress)
	}, func(*arpc.Client) { close(disconnected) })
	if err == nil {
		link.rpc, link.disconnected = client, disconnected
	}
	return err
}

func callPeer[Request, Reply any](ctx context.Context, route options, method string, body Request, reply *Reply) error {
	var err error
	if route.sshDirectory == "" {
		route.sshDirectory, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	if route.environment == nil {
		route.environment = os.Environ()
	}
	auth, closeAuth, err := startSSHAuthBroker()
	if err != nil {
		return err
	}
	defer closeAuth()
	record, err := ensureLocalDaemonContext(ctx)
	if err != nil {
		return err
	}
	request := peerRequest[Request]{Route: peerRoute{route.host, route.sshDirectory, route.ssh, route.environment, route.mountDestination}, Auth: auth, Body: body}
	return callDaemon(ctx, record.daemonEndpoint, method, request, reply)
}

func registerPeerControl[Request, Reply any](server *arpc.Server, record daemonRecord, peers *peerControls,
	method string, timeout func(Request) time.Duration, run func(context.Context, *peerControl, Request) (Reply, error)) {
	registerDaemonRPC(server, record, method, func(_ context.Context, req peerRequest[Request]) (reply Reply, err error) {
		err = peers.use(req.Route, req.Auth, timeout(req.Body), func(ctx context.Context, link *peerControl) error {
			var err error
			reply, err = run(ctx, link, req.Body)
			return err
		})
		return reply, err
	})
}

func peerCall[Request, Reply any](ctx context.Context, link *peerControl, method string, body Request) (reply Reply, err error) {
	if link.rpc == nil {
		return reply, errors.New("no remote daemon is running")
	}
	err = controlCall(ctx, link.rpc, link.record.daemonEndpoint, method, body, &reply)
	return reply, err
}

func waitRemoteDaemonShutdown(ctx context.Context, client *sshio.Client, previous string) error {
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		current, err := remoteDaemonEndpoint(ctx, client)
		if err != nil {
			return fmt.Errorf("verify remote daemon shutdown: %w", err)
		}
		if current.UID == "" {
			return nil
		}
		if current.UID != previous {
			return errors.New("remote daemon changed during shutdown")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("remote daemon did not stop: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func registerPeerControls(server *arpc.Server, record daemonRecord, activity *daemonActivity, peers *peerControls) {
	registerPeerControl(server, record, peers, "Peer.Inventory", func(string) time.Duration { return daemonRequestTimeout },
		func(ctx context.Context, link *peerControl, host string) (peerInventory, error) {
			result := peerInventory{Resources: activity.tasks.resourcesForHost(host)}
			if link.rpc == nil {
				return result, nil
			}
			snapshot, err := peerCall[struct{}, daemonSnapshot](ctx, link, "Admin.Snapshot", struct{}{})
			result.Daemon = snapshot
			return result, err
		})
	registerPeerControl(server, record, peers, "Peer.Stop", func(ids []TaskID) time.Duration {
		return daemonRequestTimeout * time.Duration(1+len(ids))
	}, func(ctx context.Context, link *peerControl, ids []TaskID) (resourceReply, error) {
		return peerCall[[]TaskID, resourceReply](ctx, link, "Task.Stop", ids)
	})
	registerPeerControl(server, record, peers, "Peer.Shutdown", func(daemonSnapshot) time.Duration { return daemonRequestTimeout },
		func(ctx context.Context, link *peerControl, snapshot daemonSnapshot) (struct{}, error) {
			if snapshot.Instance == record.UID {
				return struct{}{}, errors.New("use local kill --all for this account daemon")
			}
			if _, err := peerCall[daemonSnapshot, daemonSnapshot](ctx, link, "Admin.Shutdown", snapshot); err != nil {
				return struct{}{}, err
			}
			if err := waitRemoteDaemonShutdown(ctx, link.ssh, snapshot.Instance); err != nil {
				return struct{}{}, err
			}
			link.dropRPC()
			link.record = daemonRecord{}
			return struct{}{}, nil
		})
	registerPeerControl(server, record, peers, "Peer.Reset", func(daemonSnapshot) time.Duration { return daemonRequestTimeout },
		func(ctx context.Context, link *peerControl, snapshot daemonSnapshot) (struct{}, error) {
			if snapshot.Instance == record.UID {
				return struct{}{}, errors.New("use local kill --all --reset for this account daemon")
			}
			if snapshot.Instance != link.record.UID {
				return struct{}{}, fmt.Errorf("remote daemon changed; review again")
			}
			client := link.ssh
			stop := context.AfterFunc(ctx, func() { _ = client.Close() })
			defer stop()
			process, err := startRemoteService(ctx, client, remoteServiceSSHCommand, remoteServiceRequest{
				Release: version, Operation: "daemon-reset", Snapshot: &snapshot,
			}, os.Stderr)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, process.Wait()
		})
}
