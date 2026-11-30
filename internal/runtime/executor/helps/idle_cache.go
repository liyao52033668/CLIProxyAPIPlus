package helps

import (
	"sync"
	"sync/atomic"
	"time"
)

// idleCacheEntry wraps a cached value with the timestamp of its last access.
type idleCacheEntry[V any] struct {
	value    V
	lastUsed atomic.Int64 // unix nanoseconds of the last load/peek
}

func (e *idleCacheEntry[V]) touch() {
	e.lastUsed.Store(time.Now().UnixNano())
}

func (e *idleCacheEntry[V]) idleBeyond(now time.Time, ttl time.Duration) bool {
	return now.Sub(time.Unix(0, e.lastUsed.Load())) >= ttl
}

// idleCache is a keyed memoization map whose entries are evicted once they go
// unused for the cache TTL. It exists so per-credential state (rate limiters,
// risk counters) cannot grow without bound on a long-running server that
// rotates through many credentials or reloads config with changing values:
// every distinct key used to live forever in a package-level sync.Map.
//
// load preserves sync.Map's LoadOrStore semantics: concurrent first accesses
// for the same key observe a single created value. peek reads an existing
// entry without creating one. Eviction runs on one background goroutine per
// cache, started lazily on first load; an evicted entry is simply recreated on
// the next access (a fresh limiter, a counter reset to zero), which is the
// intended behavior for these observability/pacing workloads.
type idleCache[K comparable, V any] struct {
	mu        sync.Mutex
	entries   map[K]*idleCacheEntry[V]
	ttl       time.Duration
	sweepOnce sync.Once
}

func newIdleCache[K comparable, V any](ttl time.Duration) *idleCache[K, V] {
	return &idleCache[K, V]{entries: make(map[K]*idleCacheEntry[V]), ttl: ttl}
}

// load returns the value for key, creating it with newValue when absent.
func (c *idleCache[K, V]) load(key K, newValue func() V) V {
	c.sweepOnce.Do(c.startSweeper)
	c.mu.Lock()
	entry, ok := c.entries[key]
	if !ok {
		entry = &idleCacheEntry[V]{value: newValue()}
		entry.touch()
		c.entries[key] = entry
	}
	c.mu.Unlock()
	entry.touch()
	return entry.value
}

// peek returns the existing value for key without creating one.
func (c *idleCache[K, V]) peek(key K) (V, bool) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if !ok {
		var zero V
		return zero, false
	}
	entry.touch()
	return entry.value, true
}

// startSweeper launches the single background goroutine that evicts entries
// idle for longer than the TTL. The sweep interval is a third of the TTL,
// bounded below by one second so tiny TTLs cannot spin.
func (c *idleCache[K, V]) startSweeper() {
	interval := c.ttl / 3
	if interval < time.Second {
		interval = time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for now := range ticker.C {
			c.mu.Lock()
			for key, entry := range c.entries {
				if entry.idleBeyond(now, c.ttl) {
					delete(c.entries, key)
				}
			}
			c.mu.Unlock()
		}
	}()
}
