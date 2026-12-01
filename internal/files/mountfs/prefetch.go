package mountfs

import (
	"cmp"
	"context"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jay-waves/sshore/internal/files"
)

const VisitHistoryLimit = 1024

// VisitHistory stores relative directory paths and their time-weighted visit counts.
type VisitHistory map[string]directoryVisit
type directoryVisit struct {
	Score float64
	Last  time.Time
}

func (v directoryVisit) weight(now time.Time) float64 {
	age := now.Sub(v.Last)
	if age < 0 || age > 30*24*time.Hour {
		return 0
	}
	return v.Score * math.Exp2(-age.Hours()/(7*24))
}
func (h VisitHistory) add(key string, weight float64, now time.Time) {
	h[key] = directoryVisit{h[key].weight(now) + weight, now}
	h.trim(now)
}
func (h VisitHistory) trim(now time.Time) {
	excess := len(h) - VisitHistoryLimit
	if excess <= 0 {
		return
	}
	type candidate struct {
		key    string
		weight float64
	}
	compare := func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.weight, b.weight), cmp.Compare(a.key, b.key))
	}
	if excess == 1 {
		// The live visit path can add at most one entry.
		var worst candidate
		first := true
		for key, visit := range h {
			entry := candidate{key, visit.weight(now)}
			if first || compare(entry, worst) < 0 {
				worst = entry
				first = false
			}
		}
		delete(h, worst.key)
		return
	}

	// A merge can exceed the cap by a full session's history. Score each
	// candidate once at the same instant and remove the lowest-ranked entries.
	ranked := make([]candidate, 0, len(h))
	for key, visit := range h {
		ranked = append(ranked, candidate{key, visit.weight(now)})
	}
	slices.SortFunc(ranked, compare)
	for _, entry := range ranked[:excess] {
		delete(h, entry.key)
	}
}

// Merge combines independent mount sessions at a common scoring time.
func (h VisitHistory) Merge(delta VisitHistory, now time.Time) {
	for k, v := range h {
		if v.weight(now) <= 0 {
			delete(h, k)
		}
	}
	for k, v := range delta {
		if v.weight(now) > 0 {
			previous := h[k]
			last := v.Last
			if previous.Last.After(last) {
				last = previous.Last
			}
			h[k] = directoryVisit{previous.weight(last) + v.weight(last), last}
		}
	}
	h.trim(now)
}

const directoryPrefetchCount = 10
const directoryPrefetchConcurrency = 4

type directoryPrefetchBatch struct {
	targets [directoryPrefetchCount]string
	ctx     context.Context
	cancel  context.CancelFunc
}

type directoryPrefetch struct {
	fs             *backendFS
	ctx            context.Context
	mu             sync.Mutex
	history, delta VisitHistory
	lastParent     string
	scheduled      time.Time
	latest         *directoryPrefetchBatch
	pending        chan *directoryPrefetchBatch
	done           chan struct{}
}

func startDirectoryPrefetch(ctx context.Context, fs *backendFS, history VisitHistory) *directoryPrefetch {
	p := &directoryPrefetch{fs: fs, ctx: ctx, history: history, delta: VisitHistory{}, pending: make(chan *directoryPrefetchBatch, 1), done: make(chan struct{})}
	go p.run()
	return p
}
func (p *directoryPrefetch) schedule(parent string, entries []os.FileInfo) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return
	}
	now := time.Now()
	prefix := strings.TrimSuffix(p.fs.root, "/") + "/"
	if parent != p.fs.root && !strings.HasPrefix(parent, prefix) {
		return
	}
	if parent != p.lastParent && parent != p.fs.root {
		key := strings.TrimPrefix(parent, prefix)
		p.delta.add(key, 1, now)
	}
	type candidate struct {
		dir    string
		weight float64
	}
	var ranked [directoryPrefetchCount]candidate
	visible := 0
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !e.IsDir() || e.Mode()&os.ModeSymlink != 0 || files.ValidateName(name) != nil {
			continue
		}
		visible++
		dir := path.Join(parent, name)
		key := strings.TrimPrefix(dir, prefix)
		weight := p.history[key].weight(now) + p.delta[key].weight(now)
		if visible > directoryPrefetchCount && weight == 0 {
			continue
		}
		for i, other := range ranked[:] {
			if dir == other.dir {
				break
			}
			if other.dir == "" || weight > other.weight || weight == other.weight && dir < other.dir {
				copy(ranked[i+1:], ranked[i:])
				ranked[i] = candidate{dir: dir, weight: weight}
				break
			}
		}
	}
	var best [directoryPrefetchCount]string
	for i, entry := range ranked {
		if visible > directoryPrefetchCount && entry.weight == 0 {
			break
		}
		best[i] = entry.dir
	}
	var previous [directoryPrefetchCount]string
	if p.latest != nil {
		previous = p.latest.targets
	}
	if parent == p.lastParent && best == previous && now.Sub(p.scheduled) < ftpDirectoryTTL {
		return
	}
	p.lastParent, p.scheduled = parent, now
	if p.latest != nil {
		p.latest.cancel()
		p.latest = nil
	}
	// Scheduling owns replacement of the single pending batch. The worker
	// can take the immutable batch directly without reacquiring the lock.
	select {
	case <-p.pending:
	default:
	}
	if best[0] != "" {
		ctx, cancel := context.WithCancel(p.ctx)
		p.latest = &directoryPrefetchBatch{targets: best, ctx: ctx, cancel: cancel}
		p.pending <- p.latest
	}
}
func (p *directoryPrefetch) run() {
	defer close(p.done)
	for {
		select {
		case <-p.ctx.Done():
			return
		case batch := <-p.pending:
			if batch.ctx.Err() == nil {
				p.prefetchBatch(batch.ctx, batch.targets[:])
			}
			batch.cancel()
		}
	}
}

func (p *directoryPrefetch) prefetchBatch(ctx context.Context, dirs []string) {
	if end := slices.Index(dirs, ""); end >= 0 {
		dirs = dirs[:end]
	}
	var next atomic.Int32
	var workers sync.WaitGroup
	for range min(len(dirs), directoryPrefetchConcurrency) {
		workers.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(dirs) {
					return
				}
				dir := dirs[i]
				p.fs.notifications.ensure(ctx, dir)
				if ctx.Err() != nil {
					return
				}
				listing, cancel := context.WithTimeout(ctx, 2*time.Second)
				_, _ = p.fs.loadDirectoryMode(listing, dir, true)
				cancel()
			}
		})
	}
	workers.Wait()
}
