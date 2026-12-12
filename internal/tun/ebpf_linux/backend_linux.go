//go:build linux

package linux

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
)

//go:embed bpf/tunless_bpf.o
var program []byte

type Packet struct {
	Dst     netip.AddrPort
	Payload []byte
}

func (p Packet) Validate() error {
	if !p.Dst.IsValid() || p.Dst.Port() == 0 || p.Dst.Addr().Zone() != "" {
		return errors.New("invalid UDP destination")
	}
	// The 16-bit datagram length includes the eight-byte UDP header.
	if len(p.Payload) > 65535-8 {
		return errors.New("UDP payload too large")
	}
	return nil
}

type PacketPort interface {
	ReadPacket(context.Context) (Packet, error)
	WritePacket(context.Context, Packet) error
	Close() error
}

type Flow struct {
	Proto   uint8
	OrigDst netip.AddrPort
	Conn    net.Conn
	Packets PacketPort
}

type Backend struct {
	CgroupPath       string
	LowLatency       func(netip.Addr) bool
	NetworkNamespace string
	Address          string

	mu         sync.Mutex
	cancel     context.CancelFunc
	listeners  []net.Listener
	udp        []*net.UDPConn
	links      []link.Link
	collection *ebpf.Collection
	flows      chan Flow
	wg         sync.WaitGroup
	sessions   map[udpSessionKey]*packetPort
}

func (b *Backend) Start(ctx context.Context) (<-chan Flow, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		return nil, errors.New("linux backend already started")
	}
	if b.CgroupPath == "" {
		return nil, errors.New("linux backend requires a cgroup v2 path")
	}
	if err := rlimit.RemoveMemlock(); err != nil && !errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("memlock: %w", err)
	}
	port, listeners, udp, err := listenSockets(b.Address, b.NetworkNamespace)
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		for _, c := range udp {
			_ = c.Close()
		}
	}
	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(program))
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("read eBPF object: %w", err)
	}
	collection, err := ebpf.NewCollection(spec)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("load eBPF programs: %w", err)
	}
	config := [8]byte{127, 0, 0, 1}
	binary.BigEndian.PutUint16(config[4:6], port)
	if err = collection.Maps["config_map"].Put(uint32(0), config[:]); err != nil {
		collection.Close()
		cleanup()
		return nil, fmt.Errorf("configure eBPF: %w", err)
	}
	attachments := []struct {
		name   string
		attach ebpf.AttachType
	}{
		{"connect4", ebpf.AttachCGroupInet4Connect}, {"established", ebpf.AttachCGroupSockOps},
		{"udp_sendmsg4", ebpf.AttachCGroupUDP4Sendmsg}, {"udp_recvmsg4", ebpf.AttachCGroupUDP4Recvmsg},
	}
	var links []link.Link
	for _, item := range attachments {
		lnk, e := link.AttachCgroup(link.CgroupOptions{Path: b.CgroupPath, Attach: item.attach, Program: collection.Programs[item.name]})
		if e != nil {
			for _, old := range links {
				_ = old.Close()
			}
			collection.Close()
			cleanup()
			return nil, fmt.Errorf("attach %s: %w", item.name, e)
		}
		links = append(links, lnk)
	}
	ctx, b.cancel = context.WithCancel(ctx)
	b.listeners = listeners
	b.udp = udp
	b.links = links
	b.collection = collection
	b.flows = make(chan Flow)
	b.sessions = make(map[udpSessionKey]*packetPort)
	for _, ln := range listeners {
		b.wg.Add(1)
		go b.accept(ctx, ln)
	}
	b.wg.Add(1)
	go b.readPackets4(ctx, udp[0])
	flows := b.flows
	go func() {
		b.wg.Wait()
		close(flows)
	}()
	go func() { <-ctx.Done(); b.closeResources() }()
	return b.flows, nil
}

const (
	DestinationTCP uint8 = 1 << iota
	DestinationUDP
)

func (b *Backend) UpdateDestination(addr netip.Addr, protocol uint8, enabled bool) error {
	if !addr.Is4() || !netip.MustParsePrefix("127.9.0.0/16").Contains(addr) {
		return errors.New("Linux eBPF imports require a virtual destination")
	}
	if protocol == 0 || protocol&^(DestinationTCP|DestinationUDP) != 0 {
		return fmt.Errorf("invalid Linux eBPF destination protocol mask %d", protocol)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.collection == nil {
		return net.ErrClosed
	}
	a := addr.As4()
	key := a[:]
	destinations := b.collection.Maps["dest4"]
	var mask uint8
	if err := destinations.Lookup(key, &mask); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return err
	}
	if enabled {
		mask |= protocol
	} else {
		mask &^= protocol
	}
	if mask == 0 {
		if err := destinations.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return err
		}
		return nil
	}
	return destinations.Put(key, mask)
}

func (b *Backend) Close() error {
	b.closeResources()
	b.wg.Wait()
	return nil
}
func (b *Backend) closeResources() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		b.cancel()
	}
	// Stop new kernel redirection before closing its userspace endpoints. This
	// avoids a teardown window in which fresh connections are sent to dead
	// listeners.
	for _, lnk := range b.links {
		_ = lnk.Close()
	}
	b.links = nil
	for _, ln := range b.listeners {
		_ = ln.Close()
	}
	b.listeners = nil
	for _, c := range b.udp {
		_ = c.Close()
	}
	b.udp = nil
	if b.collection != nil {
		b.collection.Close()
		b.collection = nil
	}
}
