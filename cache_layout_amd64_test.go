//go:build amd64

package lru

import (
	"testing"
	"unsafe"
)

func TestAMD64CacheLineLayout(t *testing.T) {
	const cacheLine = uintptr(64)
	assertAligned := func(t *testing.T, name string, ptr unsafe.Pointer) {
		t.Helper()
		if addr := uintptr(ptr); addr%cacheLine != 0 {
			t.Fatalf("%s address %#x is not 64-byte aligned", name, addr)
		}
	}

	var (
		lruShard   lrushard[int64, int64]
		ttlShard   ttlshard[int64, int64]
		bytesShard bytesshard
		hotCounter hotCounter
	)
	if got := unsafe.Sizeof(lruShard); got != 128 {
		t.Fatalf("lrushard size = %d, want 128", got)
	}
	if got := unsafe.Sizeof(ttlShard); got != 128 {
		t.Fatalf("ttlshard size = %d, want 128", got)
	}
	if got := unsafe.Sizeof(bytesShard); got != 128 {
		t.Fatalf("bytesshard size = %d, want 128", got)
	}
	if got := unsafe.Sizeof(hotCounter); got != 64 {
		t.Fatalf("hotCounter size = %d, want 64", got)
	}
	if got := unsafe.Offsetof(lruShard.hot); got != 64 {
		t.Fatalf("lrushard.hot offset = %d, want 64", got)
	}
	if got := unsafe.Offsetof(ttlShard.hot); got != 64 {
		t.Fatalf("ttlshard.hot offset = %d, want 64", got)
	}
	if got := unsafe.Offsetof(bytesShard.hot); got != 64 {
		t.Fatalf("bytesshard.hot offset = %d, want 64", got)
	}

	shardCounts := []uint32{1, 2, 4, 8, 16, 64, 512}
	capacities := []int{1, 16, 17, 127, 8192}
	for _, capacity := range capacities {
		for _, shards := range shardCounts {
			var (
				lruCache LRUCache[int64, int64]
				ttlCache TTLCache[int64, int64]
			)
			if got := unsafe.Offsetof(lruCache.shards); got != 128 {
				t.Fatalf("LRUCache.shards offset = %d, want 128", got)
			}
			if got := unsafe.Offsetof(ttlCache.shards); got != 128 {
				t.Fatalf("TTLCache.shards offset = %d, want 128", got)
			}

			lruCachePtr := NewLRUCache[int64, int64](capacity, WithShards[int64, int64](shards))
			ttlCachePtr := NewTTLCache[int64, int64](capacity, WithShards[int64, int64](shards))
			assertAligned(t, "LRU shards[0]", unsafe.Pointer(&lruCachePtr.shards[0]))
			assertAligned(t, "TTL shards[0]", unsafe.Pointer(&ttlCachePtr.shards[0]))
			assertAligned(t, "LRU hotGets[0]", unsafe.Pointer(&lruCachePtr.hotGets[0]))
			assertAligned(t, "TTL hotGets[0]", unsafe.Pointer(&ttlCachePtr.hotGets[0]))

			for i := uint32(0); i <= lruCachePtr.mask; i++ {
				ls := &lruCachePtr.shards[i]
				ts := &ttlCachePtr.shards[i]
				assertAligned(t, "LRU shard", unsafe.Pointer(ls))
				assertAligned(t, "TTL shard", unsafe.Pointer(ts))
				assertAligned(t, "LRU hot", unsafe.Add(unsafe.Pointer(ls), unsafe.Offsetof(ls.hot)))
				assertAligned(t, "TTL hot", unsafe.Add(unsafe.Pointer(ts), unsafe.Offsetof(ts.hot)))
				assertAligned(t, "LRU links", unsafe.Pointer(ls.links))
				assertAligned(t, "TTL links", unsafe.Pointer(ts.links))
				assertAligned(t, "LRU table", unsafe.Pointer(&ls.tableBuckets[0]))
				assertAligned(t, "TTL table", unsafe.Pointer(&ts.tableBuckets[0]))
			}
		}
	}

	bytesShardCounts := []uint8{1, 2, 4, 8, 16, 32, 64, 128, 255}
	bytesCapacities := []uint32{1, 16, 17, 127, 8192}
	for _, capacity := range bytesCapacities {
		for _, shards := range bytesShardCounts {
			cache := NewBytesCache(shards, capacity)
			assertAligned(t, "Bytes hotGets[0]", unsafe.Pointer(&cache.hotGets[0]))
			for i := uint32(0); i <= cache.mask; i++ {
				s := cache.shard(i)
				assertAligned(t, "Bytes shard", unsafe.Pointer(s))
				assertAligned(t, "Bytes hot", unsafe.Add(unsafe.Pointer(s), unsafe.Offsetof(s.hot)))
				assertAligned(t, "Bytes links", unsafe.Pointer(s.links))
				assertAligned(t, "Bytes table", unsafe.Pointer(&s.tableBuckets[0]))
			}
		}
	}
}
