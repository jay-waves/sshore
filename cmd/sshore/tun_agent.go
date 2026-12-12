package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
)

func serveTunAgent(c *stdioPipe, peer peerRecord, target netip.Addr, protocol string) error {
	mux, err := sshio.NewStreamMux(c, false)
	if err != nil {
		return err
	}
	defer mux.Close()
	release := beginIncomingTask(peer, func() { _ = mux.Close() })
	defer release()
	control, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	if err := writeMessage(control, message{Type: "resource_ready", ProtocolVersion: protocolVersion}); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(io.Discard, control)
		_ = mux.Close()
	}()
	profile := tun.ParseProtocol(protocol)
	var workers sync.WaitGroup
	for {
		stream, err := mux.AcceptStream()
		if err != nil {
			workers.Wait()
			return nil
		}
		workers.Go(func() { tun.ServeFlow(stream, target, profile) })
	}
}

func writeResourceReady(c net.Conn) error {
	return writeMessage(c, message{Type: "resource_ready", ProtocolVersion: protocolVersion})
}

func relayRoute(a, b io.ReadWriteCloser) {
	copied := make(chan struct{}, 2)
	copyStream := func(dst, src io.ReadWriteCloser) {
		_, _ = io.Copy(dst, src)
		copied <- struct{}{}
	}
	go copyStream(a, b)
	go copyStream(b, a)
	<-copied
	closed := make(chan struct{})
	go func() {
		_ = b.Close()
		close(closed)
	}()
	_ = a.Close()
	<-closed
	<-copied
}

type tunAgent struct {
	process  hostServiceStream
	resource tun.Resource
	mux      *sshio.StreamMux
	control  sshio.Stream
}

func (a *tunAgent) close() {
	_ = a.mux.Close()
	_ = a.process.CloseAndWait()
}

func openTunAgent(ctx context.Context, config tunConfig, service *resourceService, env []string) (*tunAgent, error) {
	peer := service.peerTask("tunnel")
	resource := tun.Resource{Host: config.Host, Target: config.Target}
	req := remoteServiceRequest{Operation: "tun-agent", TunnelTarget: config.Target, Protocol: config.Protocol, Peer: &peer, onHost: service.observePeer}
	if config.WSL {
		process, err := startWSLHostService(ctx, config.Host, req)
		if err != nil {
			return nil, err
		}
		context.AfterFunc(ctx, func() { _ = process.CloseAndWait() })
		return connectTunAgent(process, resource)
	}
	auth := service.auth
	connection := remoteService(sshio.Options{
		Host: config.Host, Args: config.SSH, Environment: env, Directory: service.directory,
	}, req)
	connection.Confirm, connection.Secret = auth.callbacks()
	process, err := sshio.Start(ctx, withSSHDiagnostics(connection, service.logWriter(), auth), service.logWriter())
	if err != nil {
		return nil, err
	}
	dst := process.Destination()
	if _, err := tunnelPeerAddress(dst.PeerIP); err != nil {
		process.CloseAndWait()
		return nil, err
	}
	resource.SSHUser = dst.User
	resource.SSHAddress = net.JoinHostPort(dst.Host, dst.Port)
	return connectTunAgent(process, resource)
}

func connectTunAgent(process hostServiceStream, resource tun.Resource) (*tunAgent, error) {
	mux, err := sshio.NewStreamMux(process, true)
	if err != nil {
		process.CloseAndWait()
		return nil, err
	}
	agent := &tunAgent{resource: resource, process: process, mux: mux}
	control, err := mux.OpenStream()
	if err != nil {
		agent.close()
		return nil, err
	}
	reply, err := readMessage(control)
	if err == nil {
		err = peerError(reply, "tunnel agent")
	}
	if err == nil && reply.Type != "resource_ready" {
		err = fmt.Errorf("unexpected network setup response: %s", reply.Type)
	}
	if err != nil {
		agent.close()
		return nil, err
	}
	agent.control = control
	return agent, nil
}
