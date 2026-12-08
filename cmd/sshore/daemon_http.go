package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	daemonUpgrade        = "ssho-stream"
	daemonBodyLimit      = 1 << 20
	daemonRequestTimeout = 40 * time.Second
	daemonSnapshotRoute  = "/admin/snapshot"
	daemonShutdownRoute  = "/admin/shutdown"
	daemonInventoryRoute = "/tasks/inventory"
)

func taskOpenPath(uid string) string { return "/tasks/" + uid + "/open" }

func daemonRequest(ctx context.Context, record daemonEndpoint, path string, input any) (*http.Request, error) {
	var body bytes.Buffer
	if input != nil {
		if err := json.MarshalWrite(&body, input); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+record.Address+path, &body)
	if err != nil {
		return nil, err
	}
	if body.Len() != 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+record.Token)
	requestVersion := version
	if record.Version != "" && (path == daemonSnapshotRoute || path == daemonShutdownRoute) {
		// Administrative review and reset use the daemon's recorded release so
		// a newer client can safely stop an older local daemon.
		requestVersion = record.Version
	}
	req.Header.Set("Ssho-Version", requestVersion)
	return req, nil
}

var daemonHTTPClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// daemonJSON sends a daemon request and decodes its response when output is non-nil.
func daemonJSON(ctx context.Context, r daemonRecord, path string, input, output any) error {
	return daemonJSONWithTimeout(ctx, daemonRequestTimeout, r, path, input, output)
}

func daemonJSONWithTimeout(ctx context.Context, timeout time.Duration, r daemonRecord, path string, input, output any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := daemonRequest(ctx, r.daemonEndpoint, path, input)
	if err != nil {
		return err
	}
	resp, err := daemonDo(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if output == nil {
		return nil
	}
	return json.UnmarshalRead(resp.Body, output)
}

func daemonAuthorized(r *http.Request, record daemonRecord) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+record.Token)) == 1
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (s bufferedConn) Read(b []byte) (int, error)           { return s.reader.Read(b) }
func (s bufferedConn) WriteTo(w io.Writer) (int64, error)   { return s.reader.WriteTo(w) }
func (s bufferedConn) ReadSlice(delim byte) ([]byte, error) { return s.reader.ReadSlice(delim) }

func upgradeDaemonConn(ctx context.Context, c net.Conn, record daemonEndpoint, path string, input any) (stream net.Conn, result error) {
	closeConn := sync.OnceFunc(func() { _ = c.Close() })
	stop := context.AfterFunc(ctx, closeConn)
	defer func() {
		// Retire handshake cancellation before the caller takes the stream.
		stop()
		if err := ctx.Err(); err != nil {
			stream, result = nil, err
		}
		if stream == nil {
			closeConn()
		}
	}()
	req, err := daemonRequest(ctx, record, path, input)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", daemonUpgrade)
	if err = req.Write(c); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(c)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, daemonResponseError(resp)
	}
	if resp.Header.Get("Upgrade") != daemonUpgrade {
		return nil, fmt.Errorf("invalid daemon stream upgrade response")
	}
	if err := checkPeerVersion(resp.Header.Get("Ssho-Version"), "daemon"); err != nil {
		return nil, err
	}
	return bufferedConn{c, reader}, nil
}

func serveDaemonStream(w http.ResponseWriter, r *http.Request, serve func(net.Conn)) {
	if r.Header.Get("Upgrade") != daemonUpgrade || !strings.EqualFold(r.Header.Get("Connection"), "upgrade") {
		http.Error(w, "stream upgrade required", http.StatusUpgradeRequired)
		return
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nSsho-Version: %s\r\n\r\n", daemonUpgrade, version); err != nil {
		return
	}
	if rw.Flush() != nil {
		return
	}
	serve(bufferedConn{c, rw.Reader})
}

func readDaemonBody(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := decodeDaemonBody(w, r, out); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func decodeDaemonBody(w http.ResponseWriter, r *http.Request, out any) error {
	// Consume the complete body before an upgrade takes ownership of the connection.
	return json.UnmarshalRead(http.MaxBytesReader(w, r.Body, daemonBodyLimit), out)
}

func daemonDo(req *http.Request) (*http.Response, error) {
	resp, err := daemonHTTPClient.Do(req)
	if err == nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		defer resp.Body.Close()
		return nil, daemonResponseError(resp)
	}
	return resp, err
}

func daemonResponseError(resp *http.Response) error {
	if peer := resp.Header.Get("Ssho-Version"); resp.StatusCode == http.StatusConflict && peer != "" && peer != version {
		return checkPeerVersion(peer, "daemon")
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if detail := strings.TrimSpace(string(body)); detail != "" {
			return fmt.Errorf("daemon: %s", detail)
		}
	}
	return fmt.Errorf("daemon: %s", resp.Status)
}

func daemonRoutes(record daemonRecord, activity *daemonActivity, stop func()) *http.ServeMux {
	tasks := activity.tasks
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+breakawayRoute, func(w http.ResponseWriter, r *http.Request) {
		var req breakawayRequest
		if readDaemonBody(w, r, &req) {
			serveDaemonStream(w, r, func(c net.Conn) { serveBreakaway(c, req) })
		}
	})
	mux.HandleFunc("POST "+daemonInventoryRoute, func(w http.ResponseWriter, r *http.Request) {
		var prefix string
		if !readDaemonBody(w, r, &prefix) {
			return
		}
		_ = json.MarshalWrite(w, activity.liveInventory(prefix))
	})
	mux.HandleFunc("POST "+daemonSnapshotRoute, func(w http.ResponseWriter, r *http.Request) {
		_ = json.MarshalWrite(w, tasks.adminSnapshot(record))
	})
	mux.HandleFunc("POST "+daemonShutdownRoute, func(w http.ResponseWriter, r *http.Request) {
		var expected daemonSnapshot
		err := decodeDaemonBody(w, r, &expected)
		if err == nil {
			err = tasks.shutdown(record, expected)
		}
		if err != nil {
			_ = json.MarshalWrite(w, daemonAdminReply{Error: err.Error()})
			return
		}
		_ = json.MarshalWrite(w, daemonAdminReply{Snapshot: expected})
		stop()
	})
	mux.HandleFunc("POST /resources/for-host", tasks.serveResourcesForHost)
	mux.HandleFunc("POST "+daemonMountLaunchRoute, tasks.serveMountLaunch)
	mux.HandleFunc("POST /resources/prepare-host-mount", tasks.servePrepareHostMount)
	mux.HandleFunc("POST /resources/stop-confirmed", tasks.serveConfirmedResourceStops)
	mux.HandleFunc("POST /tasks/stop", tasks.serveTaskStop)
	mux.HandleFunc("POST /tasks/{id}/open", tasks.open)
	mux.HandleFunc("POST /leases", func(w http.ResponseWriter, r *http.Request) {
		var req leaseRequest
		if readDaemonBody(w, r, &req) {
			serveDaemonStream(w, r, func(c net.Conn) { activity.serve(c, req) })
		}
	})
	mux.HandleFunc("POST /shells", func(w http.ResponseWriter, r *http.Request) {
		var req hostedShellRequest
		if !readDaemonBody(w, r, &req) {
			return
		}
		if !filepath.IsAbs(req.Directory) {
			http.Error(w, "invalid shell creation", 400)
			return
		}
		shell, err := tasks.registerHostedShell(req)
		if err != nil {
			status := http.StatusConflict
			if errors.Is(err, errDaemonDraining) {
				status = http.StatusServiceUnavailable
			}
			http.Error(w, err.Error(), status)
			return
		}
		_ = json.MarshalWrite(w, shell.target())
	})
	mux.HandleFunc("POST /launch", func(w http.ResponseWriter, r *http.Request) {
		var req localDaemonRequest
		if !readDaemonBody(w, r, &req) {
			return
		}
		shell := req.Kind == "shell"
		resource := req.Kind == "resource" && req.Resource != nil
		if !(shell || resource) || !filepath.IsAbs(req.Directory) {
			http.Error(w, "invalid launch", 400)
			return
		}
		serveDaemonStream(w, r, func(c net.Conn) {
			runDaemonLaunch(c, req, tasks)
		})
	})
	return mux
}
