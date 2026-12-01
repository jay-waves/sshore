// Package packetstream monitors an SFTP client transport before response bodies are decoded.
package packetstream

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"time"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

// Limits bound outgoing requests and cumulative READDIR replies per open handle.
// A zero field disables the corresponding limit.
type Limits struct {
	PacketBytes                      uint32
	Requests                         uint32
	DirectoryEntries, DirectoryBytes uint64
}

const handshakeRequest = uint64(1) << 32 // INIT and VERSION have no request ID.

type request struct {
	started time.Time
	kind    sshfx.PacketType
	budget  *directoryBudget
}
type directoryBudget struct{ entries, bytes uint64 }

// Stream wraps one connection. Pass it as both sides of sftp.NewClientPipe.
type Stream struct {
	totals       *[256]RequestTotals
	peakRequests int
	conn         io.ReadWriteCloser
	mu           sync.Mutex
	requests     map[uint64]request
	requestWake  chan struct{} // idle/busy transition
	directories  map[string]*directoryBudget
	limits       Limits
}

var (
	_ sshfx.PacketWriter = (*Stream)(nil)
	_ sshfx.PacketFilter = (*Stream)(nil)
)

// RequestTotals aggregates completed and in-flight traffic of one packet type.
type RequestTotals struct {
	Started, Completed, Errors uint64
	SentBytes, ReceivedBytes   uint64
	TotalNS, MaxNS             int64
}

// New starts tracking a connection. Set metrics to collect per-request timings and byte counts.
func New(stream io.ReadWriteCloser, limits Limits, metrics bool) *Stream {
	w := &Stream{conn: stream, requests: make(map[uint64]request), limits: limits}
	if metrics {
		w.totals = new([256]RequestTotals)
	}
	return w
}

// Stats returns a consistent snapshot indexed by packet type. Totals and peak
// are populated when metrics were enabled at construction.
func (w *Stream) Stats() (totals [256]RequestTotals, inflight, peak int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.totals != nil {
		totals = *w.totals
	}
	return totals, len(w.requests), w.peakRequests
}

func (w *Stream) Close() error { return w.conn.Close() }

func (w *Stream) record(packet []byte, size uint32) error {
	if len(packet) < 5 {
		return fmt.Errorf("short outgoing SFTP packet")
	}
	kind := sshfx.PacketType(packet[0])
	id := binary.BigEndian.Uint32(packet[1:5])
	key := uint64(id)
	if kind == sshfx.PacketTypeInit {
		key = handshakeRequest
	}
	var handle []byte
	if kind == sshfx.PacketTypeReadDir || kind == sshfx.PacketTypeClose {
		body := sshfx.NewBuffer(packet[5:])
		handle = body.ConsumeBytes()
		if body.Err != nil {
			return fmt.Errorf("invalid SFTP handle")
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.limits.Requests != 0 && uint64(len(w.requests)) >= uint64(w.limits.Requests) {
		return fmt.Errorf("too many outstanding SFTP requests")
	}
	if _, exists := w.requests[key]; exists {
		return fmt.Errorf("duplicate outstanding SFTP request ID %d", id)
	}
	req := request{kind: kind, started: time.Now()}
	switch kind {
	case sshfx.PacketTypeReadDir: // Bind the reply even if CLOSE races with it.
		req.budget = w.directories[string(handle)]
		if req.budget == nil {
			req.budget = &directoryBudget{}
			if w.directories == nil {
				w.directories = make(map[string]*directoryBudget)
			}
			w.directories[string(handle)] = req.budget
		}
	case sshfx.PacketTypeClose:
		delete(w.directories, string(handle))
	}
	empty := len(w.requests) == 0
	w.requests[key] = req
	if empty {
		w.wakeRequestWatchLocked()
	}
	if w.totals != nil && kind != sshfx.PacketTypeInit {
		w.totals[kind].Started++
		w.totals[kind].SentBytes += uint64(size) + 4
		w.peakRequests = max(w.peakRequests, len(w.requests))
	}
	return nil
}
func (w *Stream) wakeRequestWatchLocked() {
	select {
	case w.requestWake <- struct{}{}:
	default:
	}
}

// Write handles the complete INIT frame. The client uses WriteSFTPPacket
// for requests whose header and file payload are separate slices.
func (w *Stream) Write(p []byte) (int, error) {
	if err := w.WriteSFTPPacket(p, nil); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *Stream) WriteSFTPPacket(header, payload []byte) error {
	if len(header) < 9 {
		return fmt.Errorf("short SFTP request header")
	}
	size := binary.BigEndian.Uint32(header[:4])
	if (w.limits.PacketBytes != 0 && size > w.limits.PacketBytes) || uint64(size) != uint64(len(header)-4)+uint64(len(payload)) {
		return fmt.Errorf("invalid SFTP request size %d", size)
	}
	if err := w.record(header[4:], size); err != nil {
		return err
	}
	if err := writeFull(w.conn, header); err != nil {
		return err
	}
	return writeFull(w.conn, payload)
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

// FilterSFTPPacket inspects the decoder buffer and substitutes a status only
// when a directory listing exceeds its wire budget.
func (w *Stream) FilterSFTPPacket(packet []byte) ([]byte, error) {
	if len(packet) < 5 {
		return nil, fmt.Errorf("short SFTP response")
	}
	id := binary.BigEndian.Uint32(packet[1:5])
	kind := sshfx.PacketType(packet[0])
	key := uint64(id)
	if kind == sshfx.PacketTypeVersion {
		key = handshakeRequest
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	req, ok := w.requests[key]
	if !ok {
		return packet, nil
	} // pkg/sftp diagnoses unsolicited IDs.
	delete(w.requests, key)
	if len(w.requests) == 0 {
		w.wakeRequestWatchLocked()
	}
	overBudget := false
	if req.budget != nil && kind == sshfx.PacketTypeName {
		if len(packet) < 9 {
			return nil, fmt.Errorf("short SFTP directory response")
		}
		budget := req.budget
		budget.entries += uint64(binary.BigEndian.Uint32(packet[5:9]))
		budget.bytes += uint64(len(packet))
		overBudget = (w.limits.DirectoryEntries != 0 && budget.entries > w.limits.DirectoryEntries) ||
			(w.limits.DirectoryBytes != 0 && budget.bytes > w.limits.DirectoryBytes)
	}
	if w.totals != nil && key != handshakeRequest {
		total := &w.totals[req.kind]
		elapsed := time.Since(req.started)
		total.Completed++
		total.TotalNS += int64(elapsed)
		total.MaxNS = max(total.MaxNS, int64(elapsed))
		total.ReceivedBytes += uint64(len(packet) + 4)
		if overBudget || kind == sshfx.PacketTypeStatus && len(packet) >= 9 && binary.BigEndian.Uint32(packet[5:9]) > uint32(sshfx.StatusEOF) {
			total.Errors++
		}
	}
	if overBudget {
		failure := sshfx.StatusPacket{StatusCode: sshfx.StatusFailure, ErrorMessage: "directory exceeds listing limit"}
		frame, _, err := failure.MarshalPacket(id, nil)
		if err != nil {
			return nil, err
		}
		return frame[4:], nil
	}
	return packet, nil
}
func (w *Stream) Read(p []byte) (int, error) { return w.conn.Read(p) }

// WaitTimeout reports the oldest expired request, including the initial handshake.
// It returns zero if ctx is canceled. Run one watcher per stream with a positive timeout.
// The caller owns connection shutdown.
func (w *Stream) WaitTimeout(ctx context.Context, timeout time.Duration) sshfx.PacketType {
	wake := make(chan struct{}, 1)
	w.mu.Lock()
	w.requestWake = wake
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.requestWake = nil
		w.mu.Unlock()
	}()

	timer := time.NewTimer(timeout)
	timer.Stop()
	defer timer.Stop()
	for ctx.Err() == nil {
		w.mu.Lock()
		var oldest request
		for _, request := range w.requests {
			if oldest.started.IsZero() || request.started.Before(oldest.started) {
				oldest = request
			}
		}
		expires := oldest.started.Add(timeout)
		expired := !oldest.started.IsZero() && !time.Now().Before(expires)
		w.mu.Unlock()

		if expired {
			return oldest.kind
		}
		// New requests cannot make an existing deadline sooner.
		var deadline <-chan time.Time
		if !oldest.started.IsZero() {
			timer.Reset(time.Until(expires))
			deadline = timer.C
		}
		select {
		case <-ctx.Done():
			return 0
		case <-wake:
			timer.Stop()
		case <-deadline:
		}
	}
	return 0
}
