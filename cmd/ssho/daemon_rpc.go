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

func authorizeDaemonRPC(call *arpc.Context, token string, peerVersion uint32, record Daemon) bool {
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

func registerDaemonRPC[Request, Reply any](server *arpc.Server, record Daemon, method string, handle func(context.Context, Request) (Reply, error)) {
	registerDaemonRPCThen(server, record, method, handle, nil)
}

func registerDaemonRPCThen[Request, Reply any](server *arpc.Server, record Daemon, method string,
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

func daemonControlServer(record Daemon, activity *daemonActivity, stop func()) *arpc.Server {
	server := arpc.NewServer()
	server.MaxLoad = 64
	server.Handler.SetMaxBodyLen(daemonBodyLimit)
	activity.history.register(server, record)
	registerDaemonRPC(server, record, "Shell.Confirm", func(_ context.Context, req routeConfirmation) (struct{}, error) {
		task := activity.tasks.shell(req.Instance)
		if task == nil {
			return struct{}{}, errSessionEnded
		}
		return struct{}{}, task.confirmShellRoute(req)
	})
	registerDaemonRPC(server, record, "Shell.Detach", func(_ context.Context, req pinRequest) (struct{}, error) {
		task := activity.tasks.shell(req.Instance)
		if task == nil {
			return struct{}{}, errSessionEnded
		}
		active, _, err := task.session.PinActive(req.TTL)
		if err == nil {
			err = writeAttachmentMessage(active, Header{Type: "detach_requested"})
		}
		return struct{}{}, err
	})
	registerDaemonRPC(server, record, "Shell.Targets", func(_ context.Context, q targetQuery) (targetReply, error) {
		task := activity.tasks.shell(q.Current)
		if task == nil {
			return targetReply{}, errSessionEnded
		}
		return task.sessionTargets(q)
	})
	registerDaemonRPC(server, record, "Shell.Console", func(_ context.Context, q consoleQuery) (string, error) {
		return consoleInventory(q), nil
	})
	registerDaemonRPC(server, record, "Task.Inventory", func(_ context.Context, prefix string) (inventory, error) {
		return activity.liveInventory(prefix, false), nil
	})
	registerDaemonRPC(server, record, "Task.Activity", func(_ context.Context, prefix string) (inventory, error) {
		return activity.liveInventory(prefix, true), nil
	})
	registerDaemonRPC(server, record, "Resource.ForHost", func(_ context.Context, host string) ([]TaskID, error) {
		return activity.tasks.resourcesForHost(host), nil
	})
	registerDaemonRPC(server, record, "Task.Stop", func(_ context.Context, ids []TaskID) ([]string, error) {
		return activity.tasks.stopTaskBatch(ids)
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
	registerDaemonRPC(server, record, "Shell.Create", func(_ context.Context, req shellCreateRequest) (TaskID, error) {
		if !filepath.IsAbs(req.Directory) {
			return 0, fmt.Errorf("invalid shell creation")
		}
		if !req.Hosted {
			home, err := sshoHomePath()
			if err != nil {
				return 0, err
			}
			req.Env = daemonChildEnvironment(req.Env, home)
		}
		shell, err := activity.tasks.newShell(req)
		if err != nil {
			return 0, err
		}
		return shell.id(), nil
	})
	registerDaemonRPC(server, record, "Admin.Plan", func(_ context.Context, _ struct{}) (shutdownPlan, error) {
		return activity.tasks.shutdownPlan(record), nil
	})
	registerDaemonRPCThen(server, record, "Admin.Shutdown", func(_ context.Context, plan shutdownPlan) (struct{}, error) {
		return struct{}{}, activity.tasks.shutdown(record, plan)
	}, func() {
		// ARPC Call.Write can return before the client has read the reply.
		time.AfterFunc(100*time.Millisecond, stop)
	})
	return server
}

func callDaemon[Request, Reply any](ctx context.Context, endpoint DaemonEndpoint, method string, request Request, reply *Reply) error {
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

func controlCall[Request, Reply any](ctx context.Context, client *arpc.Client, endpoint DaemonEndpoint, method string, request Request, reply *Reply) error {
	if err := checkPeerProtocol(endpoint.ProtocolVersion, "daemon"); err != nil {
		return err
	}
	wrapped := daemonRPCRequest[Request]{Token: endpoint.Token, ProtocolVersion: protocolVersion, Body: request}
	return client.CallContext(ctx, method, wrapped, reply)
}

func shellRPC[Q, R any](ctx context.Context, t *clientTransport, method string, q Q, reply *R) error {
	if t == nil || t.dialControl == nil {
		record, err := existingDaemon()
		if err != nil {
			return err
		}
		return callDaemon(ctx, record.DaemonEndpoint, method, q, reply)
	}
	client, err := newDaemonRPCClient(func() (net.Conn, error) { return t.dialControl(ctx) })
	if err != nil {
		return err
	}
	defer client.Stop()
	return controlCall(ctx, client, t.endpoint, method, q, reply)
}
