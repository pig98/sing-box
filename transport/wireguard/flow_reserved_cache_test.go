package wireguard

import (
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mkTuple(src, dst string, srcPort, dstPort uint16, proto uint8) FlowTuple {
	return FlowTuple{
		SrcAddr:  netip.MustParseAddr(src),
		DstAddr:  netip.MustParseAddr(dst),
		SrcPort:  srcPort,
		DstPort:  dstPort,
		Protocol: proto,
	}
}

// TestPerFlowReservedCache_Basic covers the simplest round-trip: Set then
// Get returns the same reserved triple. Different tuples are isolated.
func TestPerFlowReservedCache_Basic(t *testing.T) {
	c := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              10 * time.Second,
		MaxSize:          100,
		EvictionInterval: 100 * time.Millisecond,
	})
	defer c.Close()

	a := mkTuple("10.0.0.1", "1.1.1.1", 12345, 443, 6)
	b := mkTuple("10.0.0.2", "1.1.1.1", 12345, 443, 6)

	c.Set(a, [3]uint8{1, 2, 3})
	c.Set(b, [3]uint8{4, 5, 6})

	if r, ok := c.Get(a); !ok || r != ([3]uint8{1, 2, 3}) {
		t.Errorf("Get(a) = %v, %v; want {1,2,3}, true", r, ok)
	}
	if r, ok := c.Get(b); !ok || r != ([3]uint8{4, 5, 6}) {
		t.Errorf("Get(b) = %v, %v; want {4,5,6}, true", r, ok)
	}

	miss := mkTuple("10.0.0.99", "9.9.9.9", 1, 2, 6)
	if _, ok := c.Get(miss); ok {
		t.Errorf("Get(miss) should be false")
	}

	if c.Size() != 2 {
		t.Errorf("Size = %d, want 2", c.Size())
	}
}

// TestPerFlowReservedCache_Update verifies Set on an existing key overwrites
// the value (last-write-wins is the contract — last seen reserved per flow).
func TestPerFlowReservedCache_Update(t *testing.T) {
	c := NewPerFlowReservedCache(PerFlowReservedCacheOptions{TTL: time.Minute, MaxSize: 10, EvictionInterval: time.Minute})
	defer c.Close()

	k := mkTuple("10.0.0.1", "1.1.1.1", 1234, 80, 6)
	c.Set(k, [3]uint8{1, 0, 0})
	c.Set(k, [3]uint8{2, 0, 0})

	r, ok := c.Get(k)
	if !ok || r != ([3]uint8{2, 0, 0}) {
		t.Errorf("after Set update: got %v, %v; want {2,0,0}, true", r, ok)
	}
	if c.Size() != 1 {
		t.Errorf("Size after update = %d, want 1 (must not duplicate)", c.Size())
	}
}

// TestPerFlowReservedCache_TTLEviction verifies that an entry idle beyond
// TTL gets evicted by the background goroutine.
func TestPerFlowReservedCache_TTLEviction(t *testing.T) {
	c := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              50 * time.Millisecond,
		MaxSize:          10,
		EvictionInterval: 25 * time.Millisecond,
	})
	defer c.Close()

	k := mkTuple("10.0.0.1", "1.1.1.1", 1234, 80, 6)
	c.Set(k, [3]uint8{1, 2, 3})

	// Wait for TTL + at least one eviction tick.
	time.Sleep(150 * time.Millisecond)

	if _, ok := c.Get(k); ok {
		t.Errorf("entry should be evicted after TTL")
	}
}

// TestPerFlowReservedCache_TTLTouchOnGet verifies that Get refreshes
// lastSeen so a hot entry doesn't TTL-evict while in active use.
func TestPerFlowReservedCache_TTLTouchOnGet(t *testing.T) {
	c := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              100 * time.Millisecond,
		MaxSize:          10,
		EvictionInterval: 30 * time.Millisecond,
	})
	defer c.Close()

	k := mkTuple("10.0.0.1", "1.1.1.1", 1234, 80, 6)
	c.Set(k, [3]uint8{1, 2, 3})

	// Touch the entry every 30ms for 250ms — should never evict because
	// each Get refreshes lastSeen.
	end := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(end) {
		if _, ok := c.Get(k); !ok {
			t.Fatalf("entry evicted while in active use at %v", time.Since(end))
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// TestPerFlowReservedCache_MaxSizeDropOldest verifies that when the cache is
// at capacity and a new key is inserted, the oldest entry gets dropped.
func TestPerFlowReservedCache_MaxSizeDropOldest(t *testing.T) {
	c := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              time.Minute,
		MaxSize:          3,
		EvictionInterval: time.Minute, // background eviction disabled effectively
	})
	defer c.Close()

	// Insert 3 entries with increasing timestamps.
	for i := 0; i < 3; i++ {
		c.Set(mkTuple("10.0.0.1", "1.1.1.1", uint16(i), 80, 6), [3]uint8{byte(i), 0, 0})
		time.Sleep(5 * time.Millisecond)
	}
	if c.Size() != 3 {
		t.Fatalf("Size after 3 inserts = %d, want 3", c.Size())
	}

	// 4th insert should drop the oldest (port=0).
	c.Set(mkTuple("10.0.0.1", "1.1.1.1", 99, 80, 6), [3]uint8{99, 0, 0})
	if c.Size() != 3 {
		t.Fatalf("Size after eviction = %d, want 3", c.Size())
	}
	if _, ok := c.Get(mkTuple("10.0.0.1", "1.1.1.1", 0, 80, 6)); ok {
		t.Errorf("oldest entry (port=0) should have been evicted")
	}
	if _, ok := c.Get(mkTuple("10.0.0.1", "1.1.1.1", 99, 80, 6)); !ok {
		t.Errorf("newest entry (port=99) should be present")
	}
}

// TestPerFlowReservedCache_Concurrent fires Set/Get from many goroutines.
// Under -race any unprotected access surfaces.
func TestPerFlowReservedCache_Concurrent(t *testing.T) {
	c := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              time.Minute,
		MaxSize:          10000,
		EvictionInterval: time.Minute,
	})
	defer c.Close()

	const writers, readers = 8, 16
	const iters = 2000
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var hits, misses atomic.Int64

	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				select {
				case <-stop:
					return
				default:
				}
				k := mkTuple("10.0.0.1", "1.1.1.1", uint16(seed*1000+j%100), 80, 6)
				c.Set(k, [3]uint8{byte(seed), byte(j), byte(j >> 8)})
			}
		}(i)
	}

	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iters*2; j++ {
				select {
				case <-stop:
					return
				default:
				}
				k := mkTuple("10.0.0.1", "1.1.1.1", uint16(j%800), 80, 6)
				if _, ok := c.Get(k); ok {
					hits.Add(1)
				} else {
					misses.Add(1)
				}
			}
		}()
	}

	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
	t.Logf("concurrent: hits=%d misses=%d size=%d", hits.Load(), misses.Load(), c.Size())
}

// TestPerFlowReservedCache_CloseIdempotent verifies Close is safe to call
// repeatedly without panic or goroutine leak.
func TestPerFlowReservedCache_CloseIdempotent(t *testing.T) {
	c := NewPerFlowReservedCache(PerFlowReservedCacheOptions{})
	c.Close()
	c.Close()
	c.Close()

	// Set/Get after close should silently no-op (Set) or miss (Get).
	k := mkTuple("10.0.0.1", "1.1.1.1", 1, 2, 6)
	c.Set(k, [3]uint8{1, 2, 3})
	if _, ok := c.Get(k); ok {
		t.Errorf("Set after Close should be a no-op, but Get returned a value")
	}
}
