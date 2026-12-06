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
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/bojieli/tunless"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"golang.org/x/sys/unix"
)

//go:embed bpf/tunless_bpf.o
var program []byte

type Backend struct {
	CgroupPath       string
	NetworkNamespace string
	Address          string
	Filter           tunless.Filter

	mu         sync.Mutex
	cancel     context.CancelFunc
	listeners  []net.Listener
	udp        []*net.UDPConn
	links      []link.Link
	collection *ebpf.Collection
	flows      chan tunless.Flow
	wg         sync.WaitGroup
	sessions   map[udpSessionKey]*packetPort
}

func (b *Backend) Diagnostics() tunless.BackendDiagnostics {
	b.mu.Lock()
	diagnostics := tunless.BackendDiagnostics{
		Name:         "linux",
		Started:      b.collection != nil,
		Listeners:    len(b.listeners),
		UDPSockets:   len(b.udp),
		Links:        len(b.links),
		Associations: len(b.sessions),
	}
	if b.collection == nil {
		b.mu.Unlock()
		return diagnostics
	}
	diagnostics.Maps = make(map[string]tunless.MapDiagnostics, len(b.collection.Maps))
	clones := make(map[string]*ebpf.Map, len(b.collection.Maps))
	for name, m := range b.collection.Maps {
		clone, err := m.Clone()
		if err != nil {
			diagnostics.Maps[name] = tunless.MapDiagnostics{Error: err.Error()}
			continue
		}
		clones[name] = clone
	}
	b.mu.Unlock()
	for name, m := range clones {
		item := tunless.MapDiagnostics{}
		info, err := m.Info()
		if err != nil {
			item.Error = err.Error()
			diagnostics.Maps[name] = item
			_ = m.Close()
			continue
		}
		item.MaxEntries = info.MaxEntries
		item.Memlock, _ = info.Memlock()
		key := make([]byte, info.KeySize)
		value := make([]byte, info.ValueSize)
		iterator := m.Iterate()
		for iterator.Next(&key, &value) {
			item.Entries++
		}
		if err = iterator.Err(); err != nil {
			item.Error = err.Error()
		}
		diagnostics.Maps[name] = item
		_ = m.Close()
	}
	return diagnostics
}

func (b *Backend) Start(ctx context.Context) (<-chan tunless.Flow, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		return nil, errors.New("linux backend already started")
	}
	if b.CgroupPath == "" {
		return nil, errors.New("linux backend requires a cgroup v2 path")
	}
	if err := b.Filter.Validate(); err != nil {
		return nil, err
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
	if err := addSSHOExcludePID(spec); err != nil {
		cleanup()
		return nil, err
	}
	if err := addConnectAddressGate(spec); err != nil {
		cleanup()
		return nil, err
	}
	if err := addUDPAddressGate(spec); err != nil {
		cleanup()
		return nil, err
	}
	spec.Maps["exclude_pid"] = &ebpf.MapSpec{
		Name: "exclude_pid", Type: ebpf.Hash, KeySize: 4, ValueSize: 1, MaxEntries: 256,
	}
	spec.Maps["dest4"] = &ebpf.MapSpec{
		Name: "dest4", Type: ebpf.Hash, KeySize: 4, ValueSize: 1,
		MaxEntries: 4096, Flags: unix.BPF_F_NO_PREALLOC,
	}
	spec.Maps["ssh_peer_map"] = &ebpf.MapSpec{
		Name: "ssh_peer_map", Type: ebpf.Hash, KeySize: 8, ValueSize: 1,
		MaxEntries: 4096, Flags: unix.BPF_F_NO_PREALLOC,
	}
	collection, err := ebpf.NewCollection(spec)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("load eBPF programs: %w", err)
	}
	config := make([]byte, 24)
	v4 := netip.MustParseAddr("127.0.0.1").As4()
	copy(config, v4[:])
	v6 := netip.IPv6Loopback().As16()
	copy(config[4:20], v6[:])
	binary.BigEndian.PutUint16(config[20:22], port)
	if err = collection.Maps["config_map"].Put(uint32(0), config); err != nil {
		collection.Close()
		cleanup()
		return nil, fmt.Errorf("configure eBPF: %w", err)
	}
	if err = loadPrefixes(collection, "include", withMappedForms(b.Filter.IncludeDestinations)); err != nil {
		collection.Close()
		cleanup()
		return nil, err
	}
	// The floor goes in before the operator's exclusions and is not reachable
	// from the configuration: the program consults the exclusion maps before
	// the inclusion maps, so nothing a filter says can put these back.
	if err = loadPrefixes(collection, "exclude", withMappedForms(reservedCapturePrefixes())); err != nil {
		collection.Close()
		cleanup()
		return nil, err
	}
	if err = loadPrefixes(collection, "exclude", withMappedForms(b.Filter.ExcludeDestinations)); err != nil {
		collection.Close()
		cleanup()
		return nil, err
	}
	for _, pid := range sshoProcessIDs() {
		var pidKey [4]byte
		binary.NativeEndian.PutUint32(pidKey[:], pid)
		if err := collection.Maps["exclude_pid"].Put(pidKey, uint8(1)); err != nil {
			collection.Close()
			cleanup()
			return nil, fmt.Errorf("exclude ssho process %d from capture: %w", pid, err)
		}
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
	b.flows = make(chan tunless.Flow)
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

func addConnectAddressGate(spec *ebpf.CollectionSpec) error {
	return prependDestinationGate(spec, "connect4")
}

func addUDPAddressGate(spec *ebpf.CollectionSpec) error {
	return prependDestinationGate(spec, "udp_sendmsg4")
}

func prependDestinationGate(spec *ebpf.CollectionSpec, name string) error {
	program := spec.Programs[name]
	if program == nil {
		return fmt.Errorf("tunless program %s is missing", name)
	}
	prependInstructions(program, destinationGate(name))
	return nil
}

func destinationGate(name string) asm.Instructions {
	gate := asm.Instructions{asm.Mov.Reg(asm.R8, asm.R1)}
	if name == "connect4" {
		gate = append(gate,
			asm.LoadMem(asm.R0, asm.R8, 36, asm.Word),
			asm.JEq.Imm(asm.R0, 6, "destination_tcp_protocol"),
			asm.JEq.Imm(asm.R0, 17, "destination_udp_protocol"),
			asm.Ja.Label("destination_not_enabled"),
			asm.Mov.Imm(asm.R9, int32(DestinationTCP)).WithSymbol("destination_tcp_protocol"),
			asm.Ja.Label("destination_lookup"),
			asm.Mov.Imm(asm.R9, int32(DestinationUDP)).WithSymbol("destination_udp_protocol"),
		)
	} else {
		gate = append(gate, asm.Mov.Imm(asm.R9, int32(DestinationUDP)))
	}
	gate = append(gate,
		asm.StoreImm(asm.RFP, -4, 0, asm.Word).WithSymbol("destination_lookup"),
		asm.LoadMem(asm.R0, asm.R8, 4, asm.Word),
		asm.StoreMem(asm.RFP, -4, asm.R0, asm.Word),
		asm.LoadMapPtr(asm.R1, 0).WithReference("dest4"),
		asm.Mov.Reg(asm.R2, asm.RFP), asm.Add.Imm(asm.R2, -4),
		asm.FnMapLookupElem.Call(),
		asm.JEq.Imm(asm.R0, 0, "destination_not_enabled"),
		asm.LoadMem(asm.R0, asm.R0, 0, asm.Byte),
		asm.And.Reg(asm.R0, asm.R9),
		asm.JEq.Imm(asm.R0, 0, "destination_not_enabled"),
		asm.JNE.Imm(asm.R9, int32(DestinationTCP), "destination_passthrough"),
		asm.StoreImm(asm.RFP, -16, 0, asm.Word).WithSymbol("ssh_port_lookup"),
		asm.StoreImm(asm.RFP, -12, 0, asm.Word),
		asm.LoadMem(asm.R0, asm.R8, 4, asm.Word),
		asm.StoreMem(asm.RFP, -16, asm.R0, asm.Word),
		asm.LoadMem(asm.R0, asm.R8, 24, asm.Half),
		asm.StoreMem(asm.RFP, -12, asm.R0, asm.Half),
		asm.LoadMapPtr(asm.R1, 0).WithReference("ssh_peer_map"),
		asm.Mov.Reg(asm.R2, asm.RFP), asm.Add.Imm(asm.R2, -16),
		asm.FnMapLookupElem.Call(),
		asm.JNE.Imm(asm.R0, 0, "ssh_port_exempt"),
		asm.Ja.Label("destination_passthrough"),
		asm.Mov.Imm(asm.R0, 1).WithSymbol("ssh_port_exempt"),
		asm.Return(),
	)
	return append(gate,
		asm.Mov.Reg(asm.R1, asm.R8).WithSymbol("destination_passthrough"),
		asm.Ja.Label("destination_continue"),
		asm.Mov.Imm(asm.R0, 1).WithSymbol("destination_not_enabled"),
		asm.Return(),
		asm.Mov.Reg(asm.R0, asm.R0).WithSymbol("destination_continue"),
	)
}

const (
	DestinationTCP uint8 = 1 << iota
	DestinationUDP
)

func (b *Backend) UpdateDestination(addr netip.Addr, protocol uint8, enabled bool) error {
	if !addr.IsValid() || !addr.Is4() {
		return errors.New("Linux eBPF imports require an IPv4 destination")
	}
	if protocol != DestinationTCP && protocol != DestinationUDP {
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

func (b *Backend) UpdateSSHPort(addr netip.Addr, port uint16, enabled bool) error {
	if !addr.IsValid() || !addr.Is4() || port == 0 {
		return fmt.Errorf("invalid SSH peer %s:%d", addr, port)
	}
	key := make([]byte, 8)
	a := addr.As4()
	copy(key, a[:])
	binary.BigEndian.PutUint16(key[4:6], port)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.collection == nil {
		return net.ErrClosed
	}
	m := b.collection.Maps["ssh_peer_map"]
	if enabled {
		return m.Put(key, uint8(1))
	}
	if err := m.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return err
	}
	return nil
}

// sshoProcessIDs excludes this and any other account-scoped ssho daemon that
// shares the captured user slice. Their SSH carriers must remain outside the
// network import even when a separate elevated daemon owns the eBPF link.
func sshoProcessIDs() []uint32 {
	executable, err := os.Executable()
	if err != nil {
		return []uint32{uint32(os.Getpid())}
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return []uint32{uint32(os.Getpid())}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return []uint32{uint32(os.Getpid())}
	}
	var pids []uint32
	for _, entry := range entries {
		pid, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil {
			continue
		}
		path, err := os.Readlink(filepath.Join("/proc", entry.Name(), "exe"))
		if err == nil && strings.TrimSuffix(path, " (deleted)") == executable {
			pids = append(pids, uint32(pid))
		}
	}
	if len(pids) == 0 {
		return []uint32{uint32(os.Getpid())}
	}
	return pids
}

// addSSHOExcludePID keeps the daemon's SSH carrier outside its own capture.
func addSSHOExcludePID(spec *ebpf.CollectionSpec) error {
	for _, name := range []string{"connect4"} {
		program := spec.Programs[name]
		if program == nil || len(program.Instructions) < 4 {
			return fmt.Errorf("tunless %s program has an unexpected layout", name)
		}
		guard := asm.Instructions{
			asm.Mov.Reg(asm.R8, asm.R1),
			asm.FnGetCurrentPidTgid.Call(),
			asm.RSh.Imm(asm.R0, 32),
			asm.StoreMem(asm.RFP, -4, asm.R0, asm.Word),
			asm.LoadMapPtr(asm.R1, 0).WithReference("exclude_pid"),
			asm.Mov.Reg(asm.R2, asm.RFP),
			asm.Add.Imm(asm.R2, -4),
			asm.FnMapLookupElem.Call(),
			asm.JEq.Imm(asm.R0, 0, "restore_context"),
			asm.Mov.Imm(asm.R0, 1),
			asm.Return(),
			asm.Mov.Reg(asm.R1, asm.R8).WithSymbol("restore_context"),
		}
		prependInstructions(program, guard)
	}
	return nil
}

func prependInstructions(program *ebpf.ProgramSpec, prefix asm.Instructions) {
	if len(program.Instructions) > 0 && len(prefix) > 0 {
		if fn := btf.FuncMetadata(&program.Instructions[0]); fn != nil {
			prefix[0] = btf.WithFuncMetadata(prefix[0], fn)
			program.Instructions[0] = btf.WithFuncMetadata(program.Instructions[0], nil)
		}
		if source := program.Instructions[0].Source(); source != nil {
			prefix[0] = prefix[0].WithSource(source)
			program.Instructions[0] = program.Instructions[0].WithSource(nil)
		}
	}
	program.Instructions = append(prefix, program.Instructions...)
}

func loadPrefixes(collection *ebpf.Collection, kind string, prefixes []netip.Prefix) error {
	for _, prefix := range prefixes {
		prefix = prefix.Masked()
		key, name := prefixMapKey(kind, prefix)
		if err := collection.Maps[name].Put(key, uint8(1)); err != nil {
			return fmt.Errorf("load %s prefix %s: %w", kind, prefix, err)
		}
	}
	return nil
}

// prefixMapKey deliberately keeps IPv4-mapped prefixes in the IPv6 map: that
// is the address representation seen by dual-stack connect hooks.
func prefixMapKey(kind string, prefix netip.Prefix) ([]byte, string) {
	prefix = prefix.Masked()
	addr := prefix.Addr()
	name := kind + "6"
	key := make([]byte, 20)
	bits := prefix.Bits()
	if addr.Is4() {
		name = kind + "4"
		key = make([]byte, 8)
		a := addr.As4()
		copy(key[4:], a[:])
	} else {
		a := addr.As16()
		copy(key[4:], a[:])
	}
	binary.LittleEndian.PutUint32(key, uint32(bits))
	return key, name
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
