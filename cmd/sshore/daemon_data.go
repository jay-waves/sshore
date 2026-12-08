package main

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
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
	body, err := json.Marshal(input)
	if err == nil {
		err = writeDaemonData(raw, daemonDataRequest{endpoint.Token, version, kind, body})
	}
	if err == nil {
		var problem string
		err = readDaemonData(raw, &problem)
		if err == nil && problem != "" {
			err = errors.New(problem)
		}
	}
	if err == nil && stop() {
		return raw, nil
	}
	_ = raw.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, err
}

func writeDaemonData(c net.Conn, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > daemonBodyLimit {
		return errors.New("daemon data request exceeds size limit")
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(body)))
	if err := sshio.WriteFull(c, header[:]); err != nil {
		return err
	}
	return sshio.WriteFull(c, body)
}

func readDaemonData(c net.Conn, v any) error {
	var header [4]byte
	if _, err := io.ReadFull(c, header[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > daemonBodyLimit {
		return errors.New("invalid daemon data message size")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

func serveDaemonData(c net.Conn, record daemonRecord, activity *daemonActivity) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var req daemonDataRequest
	if readDaemonData(c, &req) != nil {
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(record.Token)) != 1 {
		_ = writeDaemonData(c, "unauthorized")
		return
	}
	if err := checkVersionCompatibility(record.Version, req.Version, "daemon client"); err != nil {
		_ = writeDaemonData(c, err.Error())
		return
	}
	run, err := daemonDataHandler(req, activity)
	if err != nil {
		_ = writeDaemonData(c, err.Error())
		return
	}
	if writeDaemonData(c, "") == nil {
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
