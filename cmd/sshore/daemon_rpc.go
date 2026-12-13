package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/lesismal/arpc"
	arpclog "github.com/lesismal/arpc/log"
)

func init() { arpclog.SetLevel(arpclog.LevelNone) }

const daemonBodyLimit = 1 << 20
const daemonRequestTimeout = 40 * time.Second

type daemonRPCRequest[T any] struct {
	Token           string
	ProtocolVersion uint32
	Body            T
}

func authorizeDaemonRPC(call *arpc.Context, token string, peerVersion uint32, record daemonRecord) bool {
	if subtle.ConstantTimeCompare([]byte(token), []byte(record.Token)) != 1 {
		_ = call.Error("unauthorized")
		return false
	}
	if err := checkPeerProtocol(peerVersion, "daemon client"); err != nil {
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
		if !authorizeDaemonRPC(call, request.Token, request.ProtocolVersion, record) {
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

func daemonControlServer(record daemonRecord, activity *daemonActivity, stop func()) *arpc.Server {
	server := arpc.NewServer()
	server.MaxLoad = 64
	server.Handler.SetMaxBodyLen(daemonBodyLimit)
	registerDaemonRPC(server, record, "Task.Inventory", func(_ context.Context, prefix string) (inventory, error) {
		return activity.liveInventory(prefix, false), nil
	})
	registerDaemonRPC(server, record, "Task.Activity", func(_ context.Context, prefix string) (inventory, error) {
		return activity.liveInventory(prefix, true), nil
	})
	registerDaemonRPC(server, record, "Resource.ForHost", func(_ context.Context, host string) ([]resourceView, error) {
		return activity.tasks.resourcesForHost(host), nil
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
		if request.ID == 0 || request.Hostname == "" || !validMountRoot(request.Root) {
			return struct{}{}, fmt.Errorf("invalid host mount identity")
		}
		return struct{}{}, activity.tasks.prepareHostMount(request.ID, request.Hostname, request.Address, request.Root, request.WindowsPaths)
	})
	registerDaemonRPC(server, record, "Shell.Create", func(_ context.Context, request shellCreateRequest) (sessionTarget, error) {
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
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", endpoint.ControlAddress)
	})
	if err != nil {
		return err
	}
	defer client.Stop()
	return controlCall(ctx, client, endpoint, method, request, reply)
}

func newDaemonRPCClient(dial arpc.DialerFunc) (*arpc.Client, error) {
	handler := arpc.NewHandler()
	handler.SetMaxBodyLen(daemonBodyLimit)
	handler.SetMaxReconnectTimes(1)
	var opened atomic.Bool
	return arpc.NewClient(func() (net.Conn, error) {
		if opened.Swap(true) {
			return nil, net.ErrClosed
		}
		return dial()
	}, handler)
}

func controlCall[Request, Reply any](ctx context.Context, client *arpc.Client, endpoint daemonEndpoint, method string, request Request, reply *Reply) error {
	if err := checkPeerProtocol(endpoint.ProtocolVersion, "daemon"); err != nil {
		return err
	}
	wrapped := daemonRPCRequest[Request]{Token: endpoint.Token, ProtocolVersion: protocolVersion, Body: request}
	return client.CallContext(ctx, method, wrapped, reply)
}
