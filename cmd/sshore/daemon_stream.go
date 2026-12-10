package main

import (
	"bufio"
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
	Token, Version string
	Kind           daemonDataKind
	Input          jsontext.Value
}

func openDaemonData(ctx context.Context, raw net.Conn, endpoint daemonEndpoint, kind daemonDataKind, input any) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	stream := bufferedConn{raw, bufio.NewReader(raw)}
	body, err := json.Marshal(input)
	if err == nil {
		err = writeControlJSONLimit(stream, daemonDataRequest{endpoint.Token, version, kind, body}, daemonBodyLimit)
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
	_ = raw.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, err
}

func serveDaemonData(c net.Conn, record daemonRecord, activity *daemonActivity) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	c = bufferedConn{c, bufio.NewReader(c)}
	var req daemonDataRequest
	if readControlJSONLimit(c, &req, daemonBodyLimit) != nil {
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(record.Token)) != 1 {
		_ = writeControlJSON(c, "unauthorized")
		return
	}
	if err := checkVersionCompatibility(record.Version, req.Version, "daemon client"); err != nil {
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
		var id string
		if err := json.Unmarshal(req.Input, &id); err != nil {
			return nil, err
		}
		task := activity.tasks.shell(id)
		if task == nil || req.Kind == dataNative && task.hosted {
			return nil, errors.New("task no longer exists")
		}
		return func(c net.Conn) { serveTaskCommand(c, task.serveTask) }, nil
	case dataLaunch:
		var input localDaemonRequest
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(input.Directory) {
			return nil, errors.New("invalid launch")
		}
		return func(c net.Conn) { runDaemonLaunch(c, input, activity.tasks) }, nil
	case dataLease:
		var input leaseRequest
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
		return func(c net.Conn) { activity.serve(c, input) }, nil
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
