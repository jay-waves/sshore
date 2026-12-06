// Package dev sends traffic addressed to imported SSH hosts through their
// SSH stream multiplexers using a gVisor userspace IP stack.
package dev

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"

	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// Dialer opens a flow through the SSH connection selected by destination IP.
// TCP connections carry an ordered byte stream. UDP connections preserve
// packet boundaries and return replies from the same remote association.
type Dialer interface {
	DialTCP(context.Context, netip.AddrPort) (net.Conn, error)
	DialUDP(context.Context, netip.AddrPort) (net.PacketConn, error)
}

type networkDevice interface {
	stack.LinkEndpoint
	Name() string
	Close()
}

// Session owns the TUN device, network stack and route for one imported host.
type Session struct {
	device networkDevice
	stack  *stack.Stack
	dialer Dialer
	ctx    context.Context
	cancel context.CancelFunc

	local netip.Addr
	host  netip.Addr

	workerMu sync.Mutex
	closing  bool
	workers  sync.WaitGroup
	close    sync.Once
}

// Start configures the TUN and its host route before returning.
func Start(parent context.Context, name string, localIP, hostIP netip.Addr, dialer Dialer) (*Session, error) {
	if !localIP.Is4() || !hostIP.Is4() || localIP == hostIP || dialer == nil {
		return nil, fmt.Errorf("network import requires distinct IPv4 addresses and a dialer")
	}
	dev, err := openDevice(name, 1420)
	if err != nil {
		return nil, fmt.Errorf("open TUN device: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	s := &Session{device: dev, dialer: dialer, ctx: ctx, cancel: cancel, local: localIP, host: hostIP}
	s.stack, err = createStack(dev, s)
	if err != nil {
		cancel()
		dev.Close()
		return nil, fmt.Errorf("create userspace network stack: %w", err)
	}
	if err := configureLocalAddress(dev.Name(), localIP); err != nil {
		s.closeStack()
		return nil, err
	}
	if err := addHostRoute(dev.Name(), hostIP); err != nil {
		removeLocalAddress(dev.Name(), localIP)
		s.closeStack()
		return nil, err
	}
	go func() {
		if failed, ok := dev.(interface{ Done() <-chan struct{} }); ok {
			select {
			case <-ctx.Done():
			case <-failed.Done():
				cancel()
			}
		} else {
			<-ctx.Done()
		}
		s.Close()
	}()
	return s, nil
}

func (s *Session) target(id stack.TransportEndpointID) (netip.AddrPort, bool) {
	ip, ok := netip.AddrFromSlice(id.LocalAddress.AsSlice())
	if !ok || ip != s.host {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip, id.LocalPort), true
}

func (s *Session) startWorker(run func()) bool {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.closing {
		return false
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		run()
	}()
	return true
}

// Close removes the host route and releases the device and stack.
func (s *Session) Close() {
	s.close.Do(func() {
		removeHostRoute(s.device.Name(), s.host)
		removeLocalAddress(s.device.Name(), s.local)
		s.closeStack()
	})
}

func (s *Session) closeStack() {
	s.workerMu.Lock()
	s.closing = true
	s.workerMu.Unlock()
	s.cancel()
	s.stack.Close()
	s.device.Close()
	s.stack.Wait()
	s.workers.Wait()
}
