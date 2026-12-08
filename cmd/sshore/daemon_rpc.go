package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lesismal/arpc"
	arpclog "github.com/lesismal/arpc/log"
)

func init() { arpclog.SetLevel(arpclog.LevelNone) }

const daemonBodyLimit = 1 << 20
const daemonRequestTimeout = 40 * time.Second

type daemonRPCRequest[T any] struct {
	Token, Version string
	Body           T
}

func authorizeDaemonRPC(call *arpc.Context, token, peerVersion string, record daemonRecord) bool {
	if subtle.ConstantTimeCompare([]byte(token), []byte(record.Token)) != 1 {
		_ = call.Error("unauthorized")
		return false
	}
	if err := checkVersionCompatibility(record.Version, peerVersion, "daemon client"); err != nil {
		_ = call.Error(err.Error())
		return false
	}
	return true
}

func registerDaemonRPC[Request, Reply any](server *arpc.Server, record daemonRecord, method string, handle func(context.Context, Request) (Reply, error)) {
	registerDaemonRPCThen(server, record, method, handle, nil)
}

func registerDaemonRPCThen[Request, Reply any](server *arpc.Server, record daemonRecord, method string,
	handle func(context.Context, Request) (Reply, error), afterReply func()) {
	server.Handler.Handle(method, func(call *arpc.Context) {
		var request daemonRPCRequest[Request]
		if err := call.Bind(&request); err != nil {
			_ = call.Error(err.Error())
			return
		}
		if !authorizeDaemonRPC(call, request.Token, request.Version, record) {
			return
		}
		reply, err := handle(call, request.Body)
		if err != nil {
			_ = call.Error(err.Error())
			return
		}
		if err := call.Write(reply); err != nil {
			return
		}
		if afterReply != nil {
			afterReply()
		}
	})
}

func daemonControlServer(record daemonRecord, activity *daemonActivity, peers *peerControls, stop func()) *arpc.Server {
	server := arpc.NewServer()
	server.MaxLoad = 64
	server.Handler.SetMaxBodyLen(daemonBodyLimit)
	registerPeerControls(server, record, activity, peers)
	registerDaemonRPC(server, record, "Task.Inventory", func(_ context.Context, prefix string) (inventory, error) {
		return activity.liveInventory(prefix), nil
	})
	registerDaemonRPC(server, record, "Task.Stop", func(_ context.Context, ids []TaskID) (resourceReply, error) {
		return activity.tasks.stopTaskBatch(ids), nil
	})
	registerDaemonRPC(server, record, "Resource.StopConfirmed", func(ctx context.Context, changes []resourceMutation) (resourceReply, error) {
		return activity.tasks.stopConfirmedResources(ctx, changes)
	})
	registerDaemonRPC(server, record, "Mount.Launch", func(_ context.Context, local string) (mountLaunch, error) {
		if !filepath.IsAbs(local) {
			return mountLaunch{}, fmt.Errorf("mount lookup requires an absolute path")
		}
		launch, err := activity.tasks.mountLaunch(local)
		if err == errNoRunningMount {
			return mountLaunch{}, nil
		}
		return launch, err
	})
	registerDaemonRPC(server, record, "Mount.Prepare", func(_ context.Context, request hostMountRequest) (struct{}, error) {
		if request.ID == 0 || request.Hostname == "" || !validOperationPath(request.Root) {
			return struct{}{}, fmt.Errorf("invalid host mount identity")
		}
		return struct{}{}, activity.tasks.prepareHostMount(request.ID, request.Hostname, request.Address, request.Root, request.WindowsPaths)
	})
	registerDaemonRPC(server, record, "Shell.Create", func(_ context.Context, request hostedShellRequest) (sessionTarget, error) {
		if !filepath.IsAbs(request.Directory) {
			return sessionTarget{}, fmt.Errorf("invalid shell creation")
		}
		shell, err := activity.tasks.registerHostedShell(request)
		if err != nil {
			return sessionTarget{}, err
		}
		return shell.target(), nil
	})
	registerDaemonRPC(server, record, "Admin.Snapshot", func(_ context.Context, _ struct{}) (daemonSnapshot, error) {
		return activity.tasks.adminSnapshot(record), nil
	})
	registerDaemonRPCThen(server, record, "Admin.Shutdown", func(_ context.Context, snapshot daemonSnapshot) (daemonSnapshot, error) {
		if err := activity.tasks.shutdown(record, snapshot); err != nil {
			return daemonSnapshot{}, err
		}
		return snapshot, nil
	}, func() {
		// ARPC Call.Write can return before the client has read the reply.
		time.AfterFunc(100*time.Millisecond, stop)
	})
	return server
}

func callDaemon[Request, Reply any](ctx context.Context, endpoint daemonEndpoint, method string, request Request, reply *Reply) error {
	if !validDaemonControlAddress(endpoint.ControlAddress) {
		return fmt.Errorf("invalid daemon control endpoint")
	}
	client, err := newDaemonRPCClient(func() (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", endpoint.ControlAddress)
	}, nil)
	if err != nil {
		return err
	}
	defer client.Stop()
	return controlCall(ctx, client, endpoint, method, request, reply)
}

func newDaemonRPCClient(dial arpc.DialerFunc, disconnected func(*arpc.Client)) (*arpc.Client, error) {
	handler := arpc.NewHandler()
	handler.SetMaxBodyLen(daemonBodyLimit)
	handler.SetMaxReconnectTimes(1)
	if disconnected != nil {
		var once sync.Once
		handler.HandleDisconnected(func(client *arpc.Client) { once.Do(func() { disconnected(client) }) })
	}
	var opened atomic.Bool
	return arpc.NewClient(func() (net.Conn, error) {
		if opened.Swap(true) {
			return nil, net.ErrClosed
		}
		return dial()
	}, handler)
}

func controlCall[Request, Reply any](ctx context.Context, client *arpc.Client, endpoint daemonEndpoint, method string, request Request, reply *Reply) error {
	wrapped := daemonRPCRequest[Request]{Token: endpoint.Token, Version: version, Body: request}
	return client.CallContext(ctx, method, wrapped, reply)
}
