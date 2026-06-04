// Per-flow reserved cache.
//
// Phase 1 surfaced WG header reserved via peer.Endpoint().Reserved — racy
// under per-packet reserved variation because SetEndpointFromPacket only
// stores the LATEST endpoint object per peer.
//
// Phase 2 attaches reserved to each inner packet at the wg-go boundary (via
// MetaAwareDevice.WriteMeta on server, ReadMeta on client) and caches it
// here keyed by the inner 5-tuple. The route engine (server) reads from the
// cache when a new inner conn comes up; the wg outbound (client) reads from
// the cache when forming outgoing WG packets.
//
// Implementation: hashmap + sync.RWMutex with simple TTL eviction. Default
// caps:
//   - 1M entries (estimated for /16 client × 30 flow avg ≈ 2M; safety
//     margin in production by raising to 4M or installing LRU)
//   - 5 minute TTL per entry (eviction sweep every 1 min)
//
// Both reads and writes are O(1) hashmap; eviction is amortised O(N) but
// runs out-of-band on a goroutine so hot path stays O(1).
package wireguard

import (
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// FlowTuple is the cache key. Symmetric across client / server use (both
// sides see the same inner 5-tuple, modulo direction conventions).
type FlowTuple struct {
	SrcAddr  netip.Addr
	DstAddr  netip.Addr
	SrcPort  uint16
	DstPort  uint16
	Protocol uint8 // syscall.IPPROTO_TCP / UDP / ICMP / ...
}

// flowReservedEntry is a cache value with last-access time for TTL eviction.
type flowReservedEntry struct {
	reserved [3]uint8
	lastSeen int64 // unix nanoseconds, atomic for lockless touch on Get
}

// PerFlowReservedCache is a TTL-bounded map[FlowTuple][3]uint8.
type PerFlowReservedCache struct {
	mu       sync.RWMutex
	entries  map[FlowTuple]*flowReservedEntry
	ttl      time.Duration
	maxSize  int
	stopChan chan struct{}
	closed   atomic.Bool
}

// PerFlowReservedCacheOptions configures cache size + TTL. Zero values get
// sane defaults.
type PerFlowReservedCacheOptions struct {
	TTL              time.Duration // default 5 min
	MaxSize          int           // default 1,000,000 entries
	EvictionInterval time.Duration // default 1 min
}

// NewPerFlowReservedCache builds a cache and starts the eviction goroutine.
// Caller MUST call Close when done to stop the goroutine.
func NewPerFlowReservedCache(opt PerFlowReservedCacheOptions) *PerFlowReservedCache {
	if opt.TTL == 0 {
		opt.TTL = 5 * time.Minute
	}
	if opt.MaxSize == 0 {
		opt.MaxSize = 1_000_000
	}
	if opt.EvictionInterval == 0 {
		opt.EvictionInterval = 1 * time.Minute
	}
	c := &PerFlowReservedCache{
		entries:  make(map[FlowTuple]*flowReservedEntry, 1024),
		ttl:      opt.TTL,
		maxSize:  opt.MaxSize,
		stopChan: make(chan struct{}),
	}
	go c.evictLoop(opt.EvictionInterval)
	return c
}

// Set inserts or updates an entry. Always takes the write lock so the
// reserved value is published atomically with map insertion / lookup.
// If the cache is at maxSize and the key is new, we drop the OLDEST
// entry (full sweep) — rare path, called only when caller's churn
// exceeds eviction TTL.
func (c *PerFlowReservedCache) Set(t FlowTuple, reserved [3]uint8) {
	if c.closed.Load() {
		return
	}
	now := time.Now().UnixNano()
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[t]; ok {
		atomic.StoreInt64(&e.lastSeen, now)
		e.reserved = reserved
		return
	}
	if len(c.entries) >= c.maxSize {
		c.dropOldestLocked()
	}
	c.entries[t] = &flowReservedEntry{
		reserved: reserved,
		lastSeen: now,
	}
}

// Get returns the cached reserved + whether it was found. Touches lastSeen
// to keep hot entries from TTL-evicting.
func (c *PerFlowReservedCache) Get(t FlowTuple) ([3]uint8, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[t]
	if !ok {
		return [3]uint8{}, false
	}
	atomic.StoreInt64(&e.lastSeen, time.Now().UnixNano())
	return e.reserved, true
}

// Size returns the current entry count. Mostly for tests / metrics.
func (c *PerFlowReservedCache) Size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// Close stops the eviction goroutine. Idempotent.
func (c *PerFlowReservedCache) Close() {
	if c.closed.Swap(true) {
		return
	}
	close(c.stopChan)
}

func (c *PerFlowReservedCache) evictLoop(interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-c.stopChan:
			return
		case <-tick.C:
			c.evictExpired()
		}
	}
}

func (c *PerFlowReservedCache) evictExpired() {
	cutoff := time.Now().UnixNano() - c.ttl.Nanoseconds()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		if atomic.LoadInt64(&e.lastSeen) < cutoff {
			delete(c.entries, k)
		}
	}
}

// dropOldestLocked: O(N) sweep. Called only when cache is full AND a new
// entry needs inserting — should be rare with sensibly-sized cache + TTL
// already keeping things bounded.
func (c *PerFlowReservedCache) dropOldestLocked() {
	var oldestKey FlowTuple
	var oldestTime int64 = -1
	for k, e := range c.entries {
		t := atomic.LoadInt64(&e.lastSeen)
		if oldestTime == -1 || t < oldestTime {
			oldestTime = t
			oldestKey = k
		}
	}
	if oldestTime != -1 {
		delete(c.entries, oldestKey)
	}
}
