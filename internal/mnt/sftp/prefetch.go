package sftp

import (
	"context"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
)

const visitLifetime = 30 * 24 * time.Hour

// VisitHistory maps relative directory paths to Unix timestamps in seconds.
type VisitHistory map[string]int64

func RecentVisit(stamp int64, now time.Time) bool {
	return stamp > 0 && stamp <= now.Unix() && stamp >= now.Add(-visitLifetime).Unix()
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
		p.delta[key] = max(p.delta[key], now.Unix())
	}
	type candidate struct {
		dir  string
		last int64
	}
	var ranked [directoryPrefetchCount]candidate
	visible := 0
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !e.IsDir() || e.Mode()&os.ModeSymlink != 0 || mnt.ValidateName(name) != nil {
			continue
		}
		visible++
		dir := path.Join(parent, name)
		key := strings.TrimPrefix(dir, prefix)
		last := max(p.history[key], p.delta[key])
		if !RecentVisit(last, now) {
			last = 0
		}
		if visible > directoryPrefetchCount && last == 0 {
			continue
		}
		for i, other := range ranked[:] {
			if dir == other.dir {
				break
			}
			if other.dir == "" || last > other.last || last == other.last && dir < other.dir {
				copy(ranked[i+1:], ranked[i:])
				ranked[i] = candidate{dir: dir, last: last}
				break
			}
		}
	}
	var best [directoryPrefetchCount]string
	for i, entry := range ranked {
		if visible > directoryPrefetchCount && entry.last == 0 {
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
