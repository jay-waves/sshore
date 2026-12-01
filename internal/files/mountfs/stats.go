package mountfs

import (
	"strings"
	"sync"
	"time"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/packetstream"
)

type ftpCallbackTotals struct {
	Calls          uint64
	TotalNS, MaxNS int64
}
type ftpCallback uint8

const (
	ftpCallbackOpen ftpCallback = iota
	ftpCallbackCreate
	ftpCallbackClose
	ftpCallbackRename
	ftpCallbackSetBasicInfo
	ftpCallbackReadDirectory
	ftpCallbackGetFileInfo
	ftpCallbackCount
)

var ftpCallbackNames = [ftpCallbackCount]string{
	ftpCallbackOpen:          "Open",
	ftpCallbackCreate:        "Create",
	ftpCallbackClose:         "Close",
	ftpCallbackRename:        "Rename",
	ftpCallbackSetBasicInfo:  "SetBasicInfo",
	ftpCallbackReadDirectory: "ReadDirectory",
	ftpCallbackGetFileInfo:   "GetFileInfo",
}

type ftpCallbackMetrics struct {
	mu     sync.Mutex
	totals [ftpCallbackCount]ftpCallbackTotals
}

func (m *ftpCallbackMetrics) observe(callback ftpCallback) func() {
	if m == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		elapsed := int64(time.Since(start))
		m.mu.Lock()
		defer m.mu.Unlock()
		v := &m.totals[callback]
		v.Calls++
		v.TotalNS += elapsed
		v.MaxNS = max(v.MaxNS, elapsed)
	}
}

type Stats struct {
	Requests                                                   map[string]packetstream.RequestTotals
	Inflight, PeakInflight                                     int
	Cache                                                      ftpCacheCounters
	CacheBytes, MetadataEntries, Directories, DirectoryEntries int
	Callbacks                                                  map[string]ftpCallbackTotals
}

func collectMountStats(w *packetstream.Stream, f *backendFS) Stats {
	report := Stats{Requests: make(map[string]packetstream.RequestTotals), Callbacks: make(map[string]ftpCallbackTotals)}
	requests, inflight, peak := w.Stats()
	report.Inflight, report.PeakInflight = inflight, peak
	for k, v := range requests {
		if v.Started != 0 {
			report.Requests[strings.TrimPrefix(sshfx.PacketType(k).String(), "SSH_FXP_")] = v
		}
	}
	f.cache.mu.Lock()
	report.Cache = f.cache.counters
	report.CacheBytes, report.MetadataEntries, report.Directories, report.DirectoryEntries = f.cache.bytes, f.cache.metadataEntriesLocked(), f.cache.dirs, f.cache.dirEntries
	f.cache.mu.Unlock()
	if f.metrics != nil {
		f.metrics.mu.Lock()
		callbacks := f.metrics.totals
		f.metrics.mu.Unlock()
		for k, v := range callbacks {
			if v.Calls != 0 {
				report.Callbacks[ftpCallbackNames[k]] = v
			}
		}
	}
	return report
}
func startFTPStats(w *packetstream.Stream, f *backendFS, report func(Stats)) func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				report(collectMountStats(w, f))
				return
			case <-ticker.C:
				report(collectMountStats(w, f))
			}
		}
	}()
	return func() { close(stop); <-done }
}
