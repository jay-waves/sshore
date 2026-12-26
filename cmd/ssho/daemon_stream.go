package main

import (
	"context"
	"crypto/subtle"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"net"
	"net/netip"
	"path/filepath"
	"time"
)

func validDaemonDataAddress(address string) bool {
	endpoint, err := netip.ParseAddrPort(address)
	return err == nil && endpoint.Addr() == netip.AddrFrom4([4]byte{127, 0, 0, 1}) && endpoint.Port() != 0
}

func validDaemonControlAddress(address string) bool { return validDaemonDataAddress(address) }

type daemonDataKind string

const (
	dataLaunch    daemonDataKind = "launch"
	dataLease     daemonDataKind = "lease"
	dataBreakaway daemonDataKind = "breakaway"
	dataTask      daemonDataKind = "task"
	dataNative    daemonDataKind = "native"
)

type daemonDataRequest struct {
	Token           string
	ProtocolVersion uint32
	Kind            daemonDataKind
	Input           jsontext.Value
}

func openDaemonData(ctx context.Context, stream net.Conn, endpoint DaemonEndpoint, kind daemonDataKind, input any) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	body, err := json.Marshal(input)
	if err == nil {
		err = writeControlJSONLimit(stream, daemonDataRequest{endpoint.Token, protocolVersion, kind, body}, daemonBodyLimit)
	}
	if err == nil {
		var problem string
		err = readControlJSON(stream, &problem)
		if err == nil && problem != "" {
			err = errors.New(problem)
		}
	}
	if err == nil && stop() {
		return stream, nil
	}
	_ = stream.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, err
}

func serveDaemonData(c net.Conn, record Daemon, activity *daemonActivity) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var req daemonDataRequest
	if readControlJSONLimit(c, &req, daemonBodyLimit) != nil {
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(record.Token)) != 1 {
		_ = writeControlJSON(c, "unauthorized")
		return
	}
	if err := checkPeerProtocol(req.ProtocolVersion, "daemon client"); err != nil {
		_ = writeControlJSON(c, err.Error())
		return
	}
	run, err := daemonDataHandler(req, activity)
	if err != nil {
		_ = writeControlJSON(c, err.Error())
		return
	}
	if writeControlJSON(c, "") == nil {
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		run(c)
	}
}

func daemonDataHandler(req daemonDataRequest, activity *daemonActivity) (func(net.Conn), error) {
	switch req.Kind {
	case dataTask, dataNative:
		var id TaskID
		if err := json.Unmarshal(req.Input, &id); err != nil {
			return nil, err
		}
		task := activity.tasks.shell(id)
		if task == nil || req.Kind == dataNative && task.hosted {
			return nil, errors.New("task no longer exists")
		}
		return func(c net.Conn) { serveTaskCommand(c, task.serveTask) }, nil
	case dataLaunch:
		var input resourceConfig
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(input.Directory) {
			return nil, errors.New("invalid launch")
		}
		home, err := sshoHomePath()
		if err != nil {
			return nil, err
		}
		input.Env = daemonChildEnvironment(input.Env, home)
		return func(c net.Conn) { _ = c.SetDeadline(time.Time{}); _ = runDaemonResource(c, input, activity.tasks) }, nil
	case dataLease:
		var input leaseRequest
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		return func(c net.Conn) { activity.serve(c, input, false) }, nil
	case dataBreakaway:
		var input breakawayRequest
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		return func(c net.Conn) { serveBreakaway(c, input) }, nil
	default:
		return nil, errors.New("unknown daemon data operation")
	}
}
