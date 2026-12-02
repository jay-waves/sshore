package mountfs

import (
	"context"
	"sync"
	"time"

	sftp "github.com/pkg/sftp/v2"
)

const ftpWatchLimit = 128
const ftpWatchTimeout = 3 * time.Second

// Watches are hints: TTLs remain mandatory for unsupported filesystems, symlink
// retargeting and mutations through other hard links. Never cache file contents.
type ftpNotifications struct {
	cache         *ftpMetadataCache
	mu            sync.Mutex // protects subscription state, never held during transport I/O
	dirs          map[string]ftpWatchEntry
	recency       uint64
	generation    uint64
	done          chan struct{}
	warnOnce      sync.Once
	onUnavailable func()
	queue         chan string
	workers       sync.WaitGroup
}

type ftpWatchEntry struct {
	generation uint64
	lastUse    uint64
	expires    time.Time
	confirmed  bool
	ready      chan struct{} // Non-nil while a registration is queued or in flight.
}

func newFTPNotifications(cache *ftpMetadataCache, onUnavailable func()) *ftpNotifications {
	return &ftpNotifications{cache: cache, onUnavailable: onUnavailable, dirs: make(map[string]ftpWatchEntry), done: make(chan struct{}), queue: make(chan string, ftpWatchLimit)}
}
func (n *ftpNotifications) start(ctx context.Context, client *sftp.Client) {
	if !client.SupportsDirectoryWatch() {
		n.stop(true)
		return
	}
	n.workers.Go(func() { n.subscribe(ctx, client) })
}
func (n *ftpNotifications) warn() {
	if n.onUnavailable != nil {
		n.warnOnce.Do(n.onUnavailable)
	}
}
func (n *ftpNotifications) changed(dir string) {
	if dir != "" {
		n.cache.invalidateDirectory(dir)
		return
	}
	n.mu.Lock()
	n.generation++
	n.mu.Unlock()
	n.cache.invalidateRemote()
}
func (n *ftpNotifications) stop(warn bool) {
	n.mu.Lock()
	if n.dirs == nil {
		n.mu.Unlock()
		return
	}
	n.dirs = nil
	n.mu.Unlock()

	if warn {
		n.warn()
	}
	n.cache.invalidateRemote()
	// All registration waiters also listen here. Their individual channels are
	// only for acknowledgements while the subscription table is still live.
	close(n.done)
}
func (n *ftpNotifications) Close() {
	n.stop(false)
	<-n.done
	n.workers.Wait()
}

// A slow subscription must not serialize filesystem reads. The queue
// bounds pending work; overflow leaves ordinary TTL caching in effect.
func (n *ftpNotifications) enqueue(dir string) <-chan struct{} {
	if n == nil || dir == "" {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.dirs == nil {
		return nil
	}
	entry := n.dirs[dir]
	if entry.ready != nil {
		return entry.ready
	}
	if entry.generation == n.generation && time.Now().Before(entry.expires) {
		n.recency++
		entry.lastUse = n.recency
		n.dirs[dir] = entry
		return nil
	}
	select {
	case n.queue <- dir:
		entry.ready = make(chan struct{})
		n.dirs[dir] = entry
		return entry.ready
	default:
		return nil
	}
}

func (n *ftpNotifications) ensure(ctx context.Context, dir string) {
	if done := n.enqueue(dir); done != nil {
		select {
		case <-done:
		case <-n.done:
		case <-ctx.Done():
		}
	}
}

func (n *ftpNotifications) subscribe(ctx context.Context, client *sftp.Client) {
	for {
		select {
		case <-n.done:
			return
		case dir := <-n.queue:
			n.register(ctx, client, dir)
		}
	}
}

func (n *ftpNotifications) register(ctx context.Context, client *sftp.Client, dir string) {
	n.mu.Lock()
	previous := n.dirs[dir]
	if previous.ready == nil {
		n.mu.Unlock()
		return
	}
	remove := ""
	if len(n.dirs) > ftpWatchLimit {
		count := 0
		for name, entry := range n.dirs {
			if name == dir || entry.expires.IsZero() {
				continue
			}
			count++
			if remove == "" || entry.lastUse < n.dirs[remove].lastUse {
				remove = name
			}
		}
		if count < ftpWatchLimit {
			remove = ""
		} else if old := n.dirs[remove]; old.ready != nil {
			// Keep the queued renewal and any waiters after evicting its old watch.
			n.dirs[remove] = ftpWatchEntry{ready: old.ready}
		} else {
			delete(n.dirs, remove)
		}
	}
	generation := n.generation
	n.mu.Unlock()

	request, cancel := context.WithTimeout(ctx, ftpWatchTimeout)
	defer cancel()
	// A blocked carrier write may outlast the subscription deadline. Release
	// cache waiters without interrupting unrelated file operations.
	stop := context.AfterFunc(request, func() { n.stop(ctx.Err() == nil) })
	defer stop()
	err := client.WatchDirectory(request, dir, remove)
	if request.Err() != nil {
		n.stop(ctx.Err() == nil)
		return
	}
	ttl := 30 * time.Second
	if err != nil {
		n.warn()
		ttl = time.Second
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.dirs == nil {
		return
	}
	// Cover any interval during which changes could have gone unobserved.
	if !previous.confirmed || previous.generation != generation || n.generation != generation || err != nil {
		n.cache.registered(dir)
	}
	n.recency++
	n.dirs[dir] = ftpWatchEntry{generation: generation, lastUse: n.recency, expires: time.Now().Add(ttl), confirmed: err == nil}
	close(previous.ready)
}
