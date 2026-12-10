package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"slices"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func approvedResourceRequest(session string, pid int, id string, op operation) message {
	request := message{Type: "route_resource", Name: session, PID: pid, ApprovalID: id, Operations: []operation{op}}
	return request
}

func openResourceRoute(ctx context.Context, connection recentConnection, request message, auth *sshAuthEndpoint, destination *sshio.Destination, onHost func(hostInfo)) (net.Conn, error) {
	debugf("opening approved resource route: operation=%s hops=%d", request.Type, resourceRouteHops(connection))
	o, err := buildResourceRoute(connection, &request)
	if err != nil {
		debugf("approved resource route failed: operation=%s error=%v", request.Type, err)
		return nil, err
	}
	var c net.Conn
	if o.hosted {
		c, err = openClientTransportContext(ctx, &o, nil)
	} else {
		o.environment = os.Environ()
		c, err = openRemoteShellTransport(ctx, &o, nil, auth, destination)
	}
	if err != nil {
		return nil, err
	}
	if onHost != nil {
		onHost(o.hostInfo)
	}
	endpoint, err := negotiateResourceEndpoint(ctx, c, request)
	if err != nil {
		debugf("approved resource negotiation failed: operation=%s error=%v", request.Type, err)
		return nil, err
	}
	debugf("approved resource route ready: operation=%s", request.Type)
	return endpoint, nil
}

func resourceRouteHops(connection recentConnection) int {
	hops := 0
	for current := &connection; current.Parent != nil; current = current.Parent {
		hops++
	}
	return hops
}

func buildResourceRoute(connection recentConnection, request *message) (options, error) {
	if err := validateRecentConnection(connection); err != nil {
		return options{}, err
	}
	request.Instance = connection.Instance
	root := &connection
	for ; root.Parent != nil; root = root.Parent {
		request.ResourceRoute = append(request.ResourceRoute, resourceHop{Parent: root.Parent.Instance, Token: root.RouteToken})
	}
	slices.Reverse(request.ResourceRoute)
	o := options{command: "attach", host: root.Host, session: root.Session, instance: root.Instance}
	applyConnectionOptions(&o, *root)
	return o, nil
}

func negotiateResourceEndpoint(ctx context.Context, c net.Conn, request message) (_ net.Conn, err error) {
	defer func() {
		if err != nil {
			c.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	reply, err := exchangeRouteRequest(c, request)
	if !stop() {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if err := checkPeerVersion(reply.SoftwareVersion, "resource daemon"); err != nil {
		return nil, err
	}
	if reply.Type != "resource_ready" {
		return nil, fmt.Errorf("routed resource: %s", reply.Error)
	}
	if reply.Compression != request.Compression {
		return nil, fmt.Errorf("resource did not negotiate requested compression %q", request.Compression)
	}
	return c, nil
}

// Either direction ending closes the entire task or resource route.
func relayRoute(a, b io.ReadWriteCloser) {
	copied := make(chan struct{}, 2)
	copyStream := func(dst, src io.ReadWriteCloser) {
		_, _ = io.Copy(dst, src)
		copied <- struct{}{}
	}
	go copyStream(a, b)
	go copyStream(b, a)
	<-copied

	// Start both closes independently. A protocol close can block on I/O.
	closed := make(chan struct{})
	go func() {
		_ = b.Close()
		close(closed)
	}()
	_ = a.Close()
	<-closed
	<-copied
}

func relayTCPStream(local net.Conn, stream interface {
	io.ReadWriter
	CloseWrite() error
}) {
	defer local.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(stream, local)
		_ = stream.CloseWrite()
		close(done)
	}()
	_, _ = io.Copy(local, stream)
	_ = local.Close()
	<-done
}
