//go:build windows

package dev

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wintun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

const (
	wintunRingCapacity = 0x800000
	windowsPacketQueue = 1024
)

type windowsDevice struct {
	*channel.Endpoint
	adapter *wintun.Adapter
	session wintun.Session
	event   windows.Handle
	name    string

	start  sync.Once
	close  sync.Once
	closed atomic.Bool
	ctx    context.Context
	cancel context.CancelFunc
	loops  sync.WaitGroup
}

func openDevice(name string, mtu uint32) (networkDevice, error) {
	guid := adapterGUID(name)
	adapter, err := wintun.CreateAdapter(name, "sshore", &guid)
	if err != nil {
		return nil, fmt.Errorf("create Wintun adapter: %w", err)
	}
	session, err := adapter.StartSession(wintunRingCapacity)
	if err != nil {
		_ = adapter.Close()
		return nil, fmt.Errorf("start Wintun session: %w", err)
	}
	// Wintun may get a different alias when the requested name is taken.
	// Verify ownership before configuring the interface by its alias.
	row := windows.MibIfRow2{InterfaceLuid: adapter.LUID()}
	err = windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &row)
	if err != nil || windows.UTF16ToString(row.Alias[:]) != name {
		session.End()
		_ = adapter.Close()
		if err != nil {
			return nil, fmt.Errorf("identify Wintun adapter: %w", err)
		}
		return nil, fmt.Errorf("Wintun assigned alias %q instead of %q", windows.UTF16ToString(row.Alias[:]), name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &windowsDevice{
		Endpoint: channel.New(windowsPacketQueue, mtu, ""),
		adapter:  adapter,
		session:  session,
		event:    session.ReadWaitEvent(),
		name:     name,
		ctx:      ctx,
		cancel:   cancel,
	}
	return d, nil
}

func (d *windowsDevice) Name() string          { return d.name }
func (d *windowsDevice) Type() string          { return "sshore" }
func (d *windowsDevice) Done() <-chan struct{} { return d.ctx.Done() }

func (d *windowsDevice) fail() {
	d.cancel()
	_ = windows.SetEvent(d.event)
}

func (d *windowsDevice) Attach(dispatcher stack.NetworkDispatcher) {
	d.Endpoint.Attach(dispatcher)
	d.start.Do(func() {
		d.loops.Add(2)
		go d.readLoop()
		go d.writeLoop()
	})
}

func (d *windowsDevice) readLoop() {
	defer d.loops.Done()
	for !d.closed.Load() {
		packet, err := d.session.ReceivePacket()
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			if _, waitErr := windows.WaitForSingleObject(d.event, windows.INFINITE); waitErr != nil {
				if !d.closed.Load() {
					log.Printf("wait for Wintun packet: %v", waitErr)
					d.fail()
				}
				return
			}
			if d.ctx.Err() != nil {
				return
			}
			continue
		}
		if err != nil {
			if !d.closed.Load() {
				log.Printf("read TUN packet: %v", err)
				d.fail()
			}
			return
		}
		if len(packet) == 0 {
			d.session.ReleaseReceivePacket(packet)
			continue
		}
		var protocol tcpip.NetworkProtocolNumber
		switch header.IPVersion(packet) {
		case header.IPv4Version:
			protocol = header.IPv4ProtocolNumber
		case header.IPv6Version:
			protocol = header.IPv6ProtocolNumber
		default:
			d.session.ReleaseReceivePacket(packet)
			continue
		}
		if !d.IsAttached() {
			d.session.ReleaseReceivePacket(packet)
			continue
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(packet),
		})
		d.session.ReleaseReceivePacket(packet)
		d.InjectInbound(protocol, pkt)
		pkt.DecRef()
	}
}

func (d *windowsDevice) writeLoop() {
	defer d.loops.Done()
	for {
		pkt := d.ReadContext(d.ctx)
		if pkt == nil {
			return
		}
		if !d.closed.Load() {
			if err := d.writePacket(pkt); err != nil {
				log.Printf("write TUN packet: %v", err)
				d.fail()
			}
		}
		pkt.DecRef()
	}
}

func (d *windowsDevice) writePacket(pkt *stack.PacketBuffer) error {
	packet, err := d.session.AllocateSendPacket(pkt.Size())
	if err != nil {
		// Wintun reports a full send ring as a packet drop condition.
		if errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) {
			return nil
		}
		return err
	}
	offset := 0
	views, skip := pkt.AsViewList()
	for view := views.Front(); view != nil; view = view.Next() {
		segment := view.AsSlice()
		if skip > 0 {
			if skip >= len(segment) {
				skip -= len(segment)
				continue
			}
			segment = segment[skip:]
			skip = 0
		}
		offset += copy(packet[offset:], segment)
	}
	if offset != len(packet) {
		return fmt.Errorf("Wintun packet size mismatch: copied %d of %d bytes", offset, len(packet))
	}
	d.session.SendPacket(packet)
	return nil
}

func adapterGUID(name string) windows.GUID {
	digest := md5.Sum([]byte("wintun" + name))
	guid := windows.GUID{
		Data1: binary.LittleEndian.Uint32(digest[0:4]),
		Data2: binary.LittleEndian.Uint16(digest[4:6]),
		Data3: binary.LittleEndian.Uint16(digest[6:8]),
	}
	copy(guid.Data4[:], digest[8:])
	return guid
}

func (d *windowsDevice) Close() {
	d.close.Do(func() {
		d.closed.Store(true)
		d.fail()
		d.loops.Wait()
		d.Endpoint.Close()
		d.session.End()
		_ = d.adapter.Close()
	})
}
