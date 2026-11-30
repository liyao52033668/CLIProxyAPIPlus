package helps

import (
	"sync"
	"testing"
	"time"
)

func TestIdleCacheLoadCreatesOnce(t *testing.T) {
	cache := newIdleCache[string, *int64](time.Hour)
	created := 0
	var mu sync.Mutex
	newValue := func() *int64 {
		mu.Lock()
		defer mu.Unlock()
		created++
		v := new(int64)
		*v = int64(created)
		return v
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v := cache.load("k", newValue)
			if *v != 1 {
				t.Errorf("concurrent load saw value %d, want 1", *v)
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if created != 1 {
		t.Errorf("newValue called %d times, want 1", created)
	}
}

func TestIdleCachePeekDoesNotCreate(t *testing.T) {
	cache := newIdleCache[string, *int64](time.Hour)
	if _, ok := cache.peek("missing"); ok {
		t.Fatal("peek on absent key returned ok")
	}
	want := 7
	cache.load("k", func() *int64 {
		v := int64(want)
		return &v
	})
	got, ok := cache.peek("k")
	if !ok || *got != int64(want) {
		t.Fatalf("peek after load: ok=%v value=%v, want ok with %d", ok, got, want)
	}
}

func TestIdleCacheEvictsIdleEntries(t *testing.T) {
	// Tiny TTL: the sweeper interval is bounded below by one second, so give
	// the test enough room for one sweep at ~TTL/3 (clamped to 1s).
	cache := newIdleCache[int, *int64](1500 * time.Millisecond)
	cache.load(1, func() *int64 { return new(int64) })
	cache.load(2, func() *int64 { return new(int64) })

	// Poll the raw entry count (not peek, which would refresh lastUsed and
	// keep the entries alive) until the sweeper evicts both.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		cache.mu.Lock()
		size := len(cache.entries)
		cache.mu.Unlock()
		if size == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	t.Fatalf("entries were not evicted within deadline; still %d present", len(cache.entries))
}
