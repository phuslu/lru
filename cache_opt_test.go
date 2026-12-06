package lru

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

func TestHotPathAndStatsExactnessLRU(t *testing.T) {
	// String keys (8..16 byte fast path + short + long + fresh backing slices)
	c := NewLRUCache[string, int](8, WithShards[string, int](1))
	keys := []string{
		"",
		"a",
		"ab",
		"abcd",
		"abcdefg",
		"12345678",
		"1234567890abcdef",
		"1234567890abcdef_long_key_over_16_bytes",
	}
	for i, k := range keys {
		c.Set(k, i+1)
	}
	// Trigger hot promotion on MRU head (last inserted key) and 16-byte key.
	hotKey := "1234567890abcdef"
	freshHot := strings.Clone(hotKey)
	for i := 0; i < 16; i++ {
		v, ok := c.Get(freshHot)
		if !ok || v != 7 {
			t.Fatalf("Get(%q) = (%d, %v), want (7, true)", freshHot, v, ok)
		}
	}
	// Hot Peek hit and hot GetOrLoad hit
	if v, ok := c.Peek(freshHot); !ok || v != 7 {
		t.Fatalf("Peek(%q) = (%d, %v), want (7, true)", freshHot, v, ok)
	}
	if v, err, ok := c.GetOrLoad(context.Background(), freshHot, nil); !ok || err != nil || v != 7 {
		t.Fatalf("GetOrLoad(%q) = (%d, %v, %v), want (7, nil, true)", freshHot, v, err, ok)
	}
	// Same-length different-content key and different-length key miss on hot entry
	if _, ok := c.Get("1234567890abcdeX"); ok {
		t.Fatal("unexpected hit for non-existent same-length key")
	}
	if _, ok := c.Get("short"); ok {
		t.Fatal("unexpected hit for non-existent short key")
	}
	// Non-head hit clears hot
	if v, ok := c.Get(strings.Clone(keys[0])); !ok || v != 1 {
		t.Fatalf("Get(%q) = (%d, %v), want (1, true)", keys[0], v, ok)
	}
	// Re-promote, then verify Set invalidates hot
	for i := 0; i < 12; i++ {
		c.Get(keys[0])
	}
	if prev, replaced := c.Set(keys[0], 100); !replaced || prev != 1 {
		t.Fatalf("Set replace = (%d, %v), want (1, true)", prev, replaced)
	}
	if v, ok := c.Get(keys[0]); !ok || v != 100 {
		t.Fatalf("Get after Set = (%d, %v), want (100, true)", v, ok)
	}
	// Re-promote, then verify Delete invalidates hot
	for i := 0; i < 12; i++ {
		c.Get(keys[0])
	}
	if prev := c.Delete(keys[0]); prev != 100 {
		t.Fatalf("Delete = %d, want 100", prev)
	}
	if _, ok := c.Get(keys[0]); ok {
		t.Fatal("deleted key should not hit hot cache")
	}
	// Re-promote, then verify SetIfAbsent insert invalidates hot
	for i := 0; i < 12; i++ {
		c.Get(freshHot)
	}
	c.SetIfAbsent("new_absent_key_16", 99)
	if v, ok := c.Get("new_absent_key_16"); !ok || v != 99 {
		t.Fatalf("Get after SetIfAbsent = (%d, %v), want (99, true)", v, ok)
	}

	// Verify Stats().GetCalls is exact including hot hits.
	// Counts above: 16 (freshHot) + 1 (GetOrLoad) + 2 (misses) + 1 (keys[0]) + 12 (re-promote)
	// + 1 (after Set) + 12 (re-promote) + 1 (after Delete miss) + 12 (re-promote freshHot) + 1 (new_absent) = 59
	stats := c.Stats()
	if stats.GetCalls != 59 {
		t.Fatalf("Stats().GetCalls = %d, want 59", stats.GetCalls)
	}
	if stats.Misses != 3 {
		t.Fatalf("Stats().Misses = %d, want 3", stats.Misses)
	}
}

func TestHotPathHashCollisionMismatch(t *testing.T) {
	// Force hash collision to cover key-mismatch inside matchHot for string, non-string, and TTL.
	constHasher := WithHasher[string, int](func(key unsafe.Pointer, seed uintptr) uintptr {
		return 0x12345678
	})
	c := NewLRUCache[string, int](4, WithShards[string, int](1), constHasher)
	c.Set("alpha_1234567890", 1)
	c.Set("beta__1234567890", 2)
	for i := 0; i < 10; i++ {
		if v, ok := c.Get("beta__1234567890"); !ok || v != 2 {
			t.Fatalf("Get beta = (%d, %v)", v, ok)
		}
	}
	// Same hash, different key -> matchHot returns false, falls through to locked lookup
	if v, ok := c.Get("alpha_1234567890"); !ok || v != 1 {
		t.Fatalf("Get alpha = (%d, %v)", v, ok)
	}
	if v, ok := c.Peek("alpha_1234567890"); !ok || v != 1 {
		t.Fatalf("Peek alpha = (%d, %v)", v, ok)
	}

	// Also test string key hashKindString mismatch in matchHot via direct call
	sc := NewLRUCache[string, int](4, WithShards[string, int](1))
	sc.Set("1234567890abcdef", 10)
	for i := 0; i < 10; i++ {
		sc.Get("1234567890abcdef")
	}
	h := sc.shards[0].hot.Load()
	if h == nil {
		t.Fatal("expected hot entry")
	}
	if _, ok := sc.matchHot(h, h.hash, "1234567890abcdeX", true); ok {
		t.Fatal("expected mismatch for same hash different string key")
	}
	if _, ok := sc.matchHot(h, h.hash^1, "1234567890abcdef", true); ok {
		t.Fatal("expected mismatch for different hash")
	}
}

func TestHotPathAndStatsExactnessTTL(t *testing.T) {
	setTTLClockForTest(t, 5000)

	c := NewTTLCache[string, int](8, WithShards[string, int](1))
	c.Set("perm_12345678901", 1, 0)
	c.Set("temp_12345678901", 2, 5*time.Second)
	c.Set("long_key_exceeding_sixteen_bytes", 3, 5*time.Second)

	// Promote permanent key
	freshPerm := strings.Clone("perm_12345678901")
	for i := 0; i < 12; i++ {
		if v, ok := c.Get(freshPerm); !ok || v != 1 {
			t.Fatalf("Get perm = (%d, %v)", v, ok)
		}
	}
	if v, exp, ok := c.Peek(freshPerm); !ok || v != 1 || exp != 0 {
		t.Fatalf("Peek perm = (%d, %d, %v)", v, exp, ok)
	}
	if v, err, ok := c.GetOrLoad(context.Background(), freshPerm, nil); !ok || err != nil || v != 1 {
		t.Fatalf("GetOrLoad perm = (%d, %v, %v)", v, err, ok)
	}

	// Promote TTL key
	freshTemp := strings.Clone("temp_12345678901")
	for i := 0; i < 12; i++ {
		if v, ok := c.Get(freshTemp); !ok || v != 2 {
			t.Fatalf("Get temp = (%d, %v)", v, ok)
		}
	}
	if v, exp, ok := c.Peek(freshTemp); !ok || v != 2 || exp == 0 {
		t.Fatalf("Peek temp = (%d, %d, %v)", v, exp, ok)
	}
	// Check matchHot mismatch paths
	h := c.shards[0].hot.Load()
	if h == nil {
		t.Fatal("expected ttl hot entry")
	}
	if _, _, ok := c.matchHot(h, h.hash^1, freshTemp, true); ok {
		t.Fatal("expected hash mismatch")
	}
	if _, _, ok := c.matchHot(h, h.hash, "temp_1234567890X", true); ok {
		t.Fatal("expected string key mismatch")
	}

	// Expire hot TTL key and verify Get deletes it and returns miss
	advanceTTLClockForTest(t, 10)
	if v, ok := c.Get(freshTemp); ok || v != 0 {
		t.Fatalf("expired hot key should miss: (%d, %v)", v, ok)
	}

	// SetIfAbsent expired replacement clears hot
	c.Set("exp_123456789012", 10, 2*time.Second)
	for i := 0; i < 10; i++ {
		c.Get("exp_123456789012")
	}
	advanceTTLClockForTest(t, 5)
	if prev, replaced := c.SetIfAbsent("exp_123456789012", 20, 5*time.Second); !replaced || prev != 10 {
		t.Fatalf("SetIfAbsent expired = (%d, %v), want (10, true)", prev, replaced)
	}
	if v, ok := c.Get("exp_123456789012"); !ok || v != 20 {
		t.Fatalf("Get after SetIfAbsent = (%d, %v), want (20, true)", v, ok)
	}

	// Eviction with hot entry active (Set & SetIfAbsent & Delete)
	for i := 0; i < 10; i++ {
		c.Get("exp_123456789012")
	}
	c.Delete("exp_123456789012")
	if _, ok := c.Get("exp_123456789012"); ok {
		t.Fatal("deleted ttl key should miss")
	}
	for i := 0; i < 16; i++ {
		k := fmt.Sprintf("evict_key_%06d", i)
		c.Set(k, i, time.Hour)
	}
	for i := 0; i < 10; i++ {
		c.Get("evict_key_000015")
	}
	c.SetIfAbsent("evict_absent_001", 99, time.Hour)

	// Verify sliding cache does not break sliding expiration on hot hits
	sc := NewTTLCache[string, int](8, WithShards[string, int](1), WithSliding[string, int](true))
	sc.Set("slide_0123456789", 1, 3*time.Second)
	sc.Set("slide_other_1234", 2, 3*time.Second)
	for i := 0; i < 10; i++ {
		if v, ok := sc.Get("slide_0123456789"); !ok || v != 1 {
			t.Fatalf("sliding Get = (%d, %v)", v, ok)
		}
	}
	advanceTTLClockForTest(t, 2)
	if v, ok := sc.Get("slide_0123456789"); !ok || v != 1 {
		t.Fatalf("sliding Get after 2s = (%d, %v)", v, ok)
	}
	advanceTTLClockForTest(t, 2)
	if v, ok := sc.Get("slide_0123456789"); !ok || v != 1 {
		t.Fatalf("sliding Get after another 2s = (%d, %v)", v, ok)
	}

	// Non-head hit on TTL cache with active hot clears hot
	c2 := NewTTLCache[string, int](8, WithShards[string, int](1))
	c2.Set("a_12345678901234", 1, 0)
	c2.Set("b_12345678901234", 2, time.Hour)
	for i := 0; i < 10; i++ {
		c2.Get("b_12345678901234")
	}
	if v, ok := c2.Get("a_12345678901234"); !ok || v != 1 {
		t.Fatalf("non-head permanent Get = (%d, %v)", v, ok)
	}
	for i := 0; i < 10; i++ {
		c2.Get("a_12345678901234")
	}
	if v, ok := c2.Get("b_12345678901234"); !ok || v != 2 {
		t.Fatalf("non-head ttl Get = (%d, %v)", v, ok)
	}

	// Also verify stats sum includes hotGets
	if c.Stats().GetCalls == 0 {
		t.Fatal("expected non-zero GetCalls")
	}
}

func TestHotPathAndLengthsBytesCache(t *testing.T) {
	c := NewBytesCache(1, 8)
	keys := [][]byte{
		nil,
		[]byte("a"),
		[]byte("abc"),
		[]byte("abcd"),
		[]byte("1234567"),
		[]byte("12345678"),
		[]byte("1234567890abcdef"),
		[]byte("1234567890abcdef_extra_long_bytes_key"),
	}
	for i, k := range keys {
		c.Set(k, []byte(fmt.Sprint(i)))
	}
	for i, k := range keys {
		// Copy slice to force pa != pb path in bytesEqual
		kCopy := append([]byte(nil), k...)
		if v, ok := c.Get(kCopy); !ok || string(v) != fmt.Sprint(i) {
			t.Fatalf("Get(%q) = (%q, %v)", k, v, ok)
		}
		if v, ok := c.Peek(kCopy); !ok || string(v) != fmt.Sprint(i) {
			t.Fatalf("Peek(%q) = (%q, %v)", k, v, ok)
		}
	}
	// Promote hot key on BytesCache (16-byte key)
	hotKey := []byte("1234567890abcdef")
	for i := 0; i < 12; i++ {
		kCopy := append([]byte(nil), hotKey...)
		if v, ok := c.Get(kCopy); !ok || string(v) != "6" {
			t.Fatalf("hot Get = (%q, %v)", v, ok)
		}
	}
	if v, ok := c.Peek(append([]byte(nil), hotKey...)); !ok || string(v) != "6" {
		t.Fatalf("hot Peek = (%q, %v)", v, ok)
	}
	// Mismatch on hot entry
	if _, ok := c.Get([]byte("1234567890abcdeX")); ok {
		t.Fatal("unexpected hit")
	}
	if _, ok := c.Get([]byte("short")); ok {
		t.Fatal("unexpected hit")
	}
	// Non-head hit clears hot
	if v, ok := c.Get([]byte("abcd")); !ok || string(v) != "3" {
		t.Fatalf("Get abcd = (%q, %v)", v, ok)
	}
	// Re-promote then clear via Set, Delete, SetIfAbsent, and Eviction
	for i := 0; i < 10; i++ {
		c.Get([]byte("abcd"))
	}
	c.Set([]byte("abcd"), []byte("33"))
	for i := 0; i < 10; i++ {
		c.Get([]byte("abcd"))
	}
	c.Delete([]byte("abcd"))
	for i := 0; i < 10; i++ {
		c.Get(hotKey)
	}
	c.SetIfAbsent([]byte("brandnew12345678"), []byte("99"))
	for i := 0; i < 16; i++ {
		c.Set([]byte(fmt.Sprintf("evict_%010d", i)), []byte("v"))
	}
	// Cover wyhashHashbytes with non-zero seed across all lengths
	for _, k := range keys {
		h1 := wyhashHashbytes(k, 12345)
		h2 := wyhashHashbytes(k, 12345)
		if h1 != h2 {
			t.Fatalf("non-deterministic hash for len %d", len(k))
		}
	}
	// Cover bytesshard.Get/Set hot promotion & clearing directly
	var s bytesshard
	s.Init(4)
	k1 := []byte("shard_key_123456")
	h1 := uint32(wyhashHashbytes(k1, 0))
	s.Set(h1, k1, []byte("v1"))
	for i := 0; i < 10; i++ {
		if v, ok := s.Get(h1, k1); !ok || string(v) != "v1" {
			t.Fatalf("bytesshard.Get = (%q, %v)", v, ok)
		}
	}
	k2 := []byte("shard_key_654321")
	h2 := uint32(wyhashHashbytes(k2, 0))
	s.Set(h2, k2, []byte("v2"))
	if v, ok := s.Get(h1, k1); !ok || string(v) != "v1" {
		t.Fatalf("bytesshard.Get k1 = (%q, %v)", v, ok)
	}
	s.Set(h1, k1, []byte("v1_new"))
	for i := 0; i < 10; i++ {
		s.Get(h1, k1)
	}
	if v, ok := s.Get(h2, k2); !ok || string(v) != "v2" {
		t.Fatalf("bytesshard.Get k2 = (%q, %v)", v, ok)
	}
	for i := 0; i < 10; i++ {
		s.Get(h2, k2)
	}
	s.Delete(h2, k2)
	for i := 0; i < 10; i++ {
		s.Get(h1, k1)
	}
	s.SetIfAbsent(h2, k2, []byte("v2_again"))
	for i := 0; i < 8; i++ {
		ki := []byte(fmt.Sprintf("ev_%d", i))
		s.Set(uint32(wyhashHashbytes(ki, 0)), ki, ki)
	}
	if _, ok := s.Get(uint32(wyhashHashbytes([]byte("nope"), 0)), []byte("nope")); ok {
		t.Fatal("expected miss")
	}
}

func TestKeyTypesAndHashKinds(t *testing.T) {
	// uint32 / int32
	c32 := NewLRUCache[uint32, uint32](4, WithShards[uint32, uint32](1))
	for i := uint32(0); i < 12; i++ {
		c32.Set(i, i+1)
	}
	for i := 0; i < 12; i++ {
		if v, ok := c32.Get(11); !ok || v != 12 {
			t.Fatalf("Get(11) = (%d, %v)", v, ok)
		}
	}
	if v, ok := c32.Peek(11); !ok || v != 12 {
		t.Fatalf("Peek(11) = (%d, %v)", v, ok)
	}
	if v, err, ok := c32.GetOrLoad(context.Background(), 11, nil); !ok || err != nil || v != 12 {
		t.Fatalf("GetOrLoad(11) = (%d, %v, %v)", v, err, ok)
	}
	if _, ok := c32.Get(10); !ok {
		t.Fatal("expected 10 present")
	}
	c32.SetIfAbsent(100, 101)
	c32.Delete(100)

	t32 := NewTTLCache[uint32, uint32](4, WithShards[uint32, uint32](1))
	for i := uint32(0); i < 12; i++ {
		t32.Set(i, i+1, time.Hour)
	}
	for i := 0; i < 12; i++ {
		if v, ok := t32.Get(11); !ok || v != 12 {
			t.Fatalf("TTL Get(11) = (%d, %v)", v, ok)
		}
	}
	if v, _, ok := t32.Peek(11); !ok || v != 12 {
		t.Fatalf("TTL Peek(11) = (%d, %v)", v, ok)
	}
	if v, err, ok := t32.GetOrLoad(context.Background(), 11, nil); !ok || err != nil || v != 12 {
		t.Fatalf("TTL GetOrLoad(11) = (%d, %v, %v)", v, err, ok)
	}
	t32.SetIfAbsent(100, 101, time.Hour)
	t32.Delete(100)

	// float64 (-0.0 == +0.0 must hash identically -> falls back to runtime hasher!)
	cf := NewLRUCache[float64, int](4, WithShards[float64, int](1))
	negZero := -0.0
	posZero := 0.0
	cf.Set(negZero, 42)
	if v, ok := cf.Get(posZero); !ok || v != 42 {
		t.Fatalf("float64 +0.0 should match -0.0: (%d, %v)", v, ok)
	}
	if v, ok := cf.Peek(posZero); !ok || v != 42 {
		t.Fatalf("float64 Peek +0.0: (%d, %v)", v, ok)
	}
	cf.SetIfAbsent(1.5, 2)
	cf.Delete(1.5)

	// 16-byte struct key (same size as string, must NOT use string hasher/equal!)
	type pair struct{ a, b int64 }
	cp := NewLRUCache[pair, int](4, WithShards[pair, int](1))
	for i := int64(0); i < 10; i++ {
		cp.Set(pair{i, i * 2}, int(i))
	}
	for i := 0; i < 10; i++ {
		if v, ok := cp.Get(pair{9, 18}); !ok || v != 9 {
			t.Fatalf("pair Get = (%d, %v)", v, ok)
		}
	}
	// Verify matchHot non-string mismatch path
	hp := cp.shards[0].hot.Load()
	if hp == nil {
		t.Fatal("expected hot pair")
	}
	if _, ok := cp.matchHot(hp, hp.hash, pair{0, 0}, true); ok {
		t.Fatal("expected pair mismatch")
	}
	if v, ok := cp.Peek(pair{8, 16}); !ok || v != 8 {
		t.Fatalf("pair Peek = (%d, %v)", v, ok)
	}

	tp := NewTTLCache[pair, int](4, WithShards[pair, int](1))
	for i := int64(0); i < 10; i++ {
		tp.Set(pair{i, i * 2}, int(i), time.Hour)
	}
	for i := 0; i < 10; i++ {
		tp.Get(pair{9, 18})
	}
	thp := tp.shards[0].hot.Load()
	if _, _, ok := tp.matchHot(thp, thp.hash, pair{0, 0}, true); ok {
		t.Fatal("expected ttl pair mismatch")
	}
	if v, _, ok := tp.Peek(pair{8, 16}); !ok || v != 8 {
		t.Fatalf("ttl pair Peek = (%d, %v)", v, ok)
	}
	tp.SetIfAbsent(pair{99, 99}, 99, time.Hour)
	tp.Delete(pair{99, 99})

	// uint64 / int64 (covers hashKindUint64 case in detectHashKind + GetOrLoad/Peek/Delete)
	c64 := NewLRUCache[int64, int64](4, WithShards[int64, int64](1))
	c64.Set(1, 10)
	c64.GetOrLoad(context.Background(), 1, nil)
	c64.Peek(1)
	c64.Delete(1)

	t64 := NewTTLCache[int64, int64](4, WithShards[int64, int64](1))
	t64.Set(1, 10, time.Hour)
	t64.GetOrLoad(context.Background(), 1, nil)
	t64.Peek(1)
	t64.Delete(1)

	// stringEqual & bytesEqual different-length false branch
	if stringEqual("abc", "abcd") {
		t.Fatal("stringEqual different lengths should be false")
	}
	if bytesEqual([]byte("abc"), []byte("abcd")) {
		t.Fatal("bytesEqual different lengths should be false")
	}

	// Custom key GetOrLoad on LRUCache and TTLCache
	cf.GetOrLoad(context.Background(), 99.0, func(ctx context.Context, k float64) (int, error) { return 7, nil })
	tp.GetOrLoad(context.Background(), pair{77, 77}, func(ctx context.Context, k pair) (int, time.Duration, error) { return 7, time.Hour, nil })

	// Exercise getFastHasher directly for all kinds
	for _, s := range []string{"", "abc", "abcdef", "1234567890abcdef", "1234567890abcdef_long"} {
		hf := getFastHasher[string](hashKindString)
		h1 := uint32(hf(noescape(unsafe.Pointer(&s)), 42))
		h2 := hashString(s, 42)
		if h1 != h2 {
			t.Fatalf("getFastHasher string mismatch: %x != %x", h1, h2)
		}
	}
	var u64 uint64 = 123456789
	if uint32(getFastHasher[uint64](hashKindUint64)(noescape(unsafe.Pointer(&u64)), 42)) != hashUint64(u64, 42) {
		t.Fatal("getFastHasher uint64 mismatch")
	}
	var u32 uint32 = 12345
	if uint32(getFastHasher[uint32](hashKindUint32)(noescape(unsafe.Pointer(&u32)), 42)) != hashUint32(u32, 42) {
		t.Fatal("getFastHasher uint32 mismatch")
	}
}

func TestShardDirectPathsCoverage(t *testing.T) {
	// Exercise lrushard and ttlshard direct methods (eviction, replacement, hot clear/promote)
	var ls lrushard[string, int]
	ls.Init(2, getFastHasher[string](hashKindString), 7)
	ls.hashKind = hashKindString
	k1, k2, k3 := "key1_12345678901", "key2_12345678901", "k3"
	h1, h2, h3 := hashString(k1, 7), hashString(k2, 7), hashString(k3, 7)
	ls.Set(h1, k1, 1)
	ls.Set(h1, k1, 10)
	for i := 0; i < 10; i++ {
		ls.Get(h1, k1)
	}
	ls.Set(h2, k2, 2)
	ls.Get(h1, k1)
	ls.Set(h3, k3, 3) // evicts k2 (string fast hash)
	ls.SetIfAbsent(h2, k2, 20)
	ls.Get(h2, k2)
	for i := 0; i < 10; i++ {
		ls.Get(h2, k2)
	}
	ls.Get(h1, k1) // clears hot on non-head Get
	for i := 0; i < 10; i++ {
		ls.Get(h1, k1)
	}
	ls.Delete(h1, k1) // clears hot on Delete
	ls.Get(hashString("missing", 7), "missing")

	var ls64 lrushard[uint64, int]
	ls64.Init(1, getFastHasher[uint64](hashKindUint64), 7)
	ls64.hashKind = hashKindUint64
	ls64.Set(hashUint64(1, 7), 1, 1)
	ls64.Set(hashUint64(2, 7), 2, 2)
	ls64.SetIfAbsent(hashUint64(3, 7), 3, 3)

	var ls32 lrushard[uint32, int]
	ls32.Init(1, getFastHasher[uint32](hashKindUint32), 7)
	ls32.hashKind = hashKindUint32
	ls32.Set(hashUint32(1, 7), 1, 1)
	ls32.Set(hashUint32(2, 7), 2, 2)
	ls32.SetIfAbsent(hashUint32(3, 7), 3, 3)

	// ttlshard direct paths
	setTTLClockForTest(t, 6000)
	var ts ttlshard[string, int]
	ts.Init(2, getFastHasher[string](hashKindString), 7)
	ts.hashKind = hashKindString
	ts.Set(h1, k1, 1, 0)
	ts.Set(h1, k1, 10, 5*time.Second)
	for i := 0; i < 10; i++ {
		ts.Get(h1, k1)
	}
	ts.Set(h2, k2, 2, 0)
	for i := 0; i < 10; i++ {
		ts.Get(h2, k2)
	}
	ts.Get(h1, k1) // non-head TTL hit clears hot
	ts.Set(h3, k3, 3, 0)
	ts.SetIfAbsent(h2, k2, 20, 5*time.Second)
	for i := 0; i < 10; i++ {
		ts.Get(h2, k2)
	}
	advanceTTLClockForTest(t, 10)
	ts.Get(h2, k2) // expired clears hot
	ts.Set(h1, k1, 1, 0)
	for i := 0; i < 10; i++ {
		ts.Get(h1, k1)
	}
	ts.Delete(h1, k1)

	var ts64 ttlshard[uint64, int]
	ts64.Init(1, getFastHasher[uint64](hashKindUint64), 7)
	ts64.hashKind = hashKindUint64
	ts64.Set(hashUint64(1, 7), 1, 1, 0)
	ts64.Set(hashUint64(2, 7), 2, 2, 0)
	ts64.SetIfAbsent(hashUint64(3, 7), 3, 3, 0)

	var ts32 ttlshard[uint32, int]
	ts32.Init(1, getFastHasher[uint32](hashKindUint32), 7)
	ts32.hashKind = hashKindUint32
	ts32.Set(hashUint32(1, 7), 1, 1, 0)
	ts32.Set(hashUint32(2, 7), 2, 2, 0)
	ts32.SetIfAbsent(hashUint32(3, 7), 3, 3, 0)

	// Sliding ttlshard direct Get + miss + custom key eviction
	ts.sliding = true
	ts.Set(h1, k1, 1, 5*time.Second)
	ts.Get(h1, k1)
	ts.Get(hashString("missing_ttl", 7), "missing_ttl")
	ts.Set(h1, k1, 2, 0)
	type customPair struct{ a, b int64 }
	var tsCustom ttlshard[customPair, int]
	tsCustom.Init(1, getRuntimeHasher[customPair](), 7)
	p1, p2 := customPair{1, 1}, customPair{2, 2}
	tsCustom.Set(uint32(tsCustom.tableHasher(noescape(unsafe.Pointer(&p1)), 7)), p1, 1, 0)
	tsCustom.Set(uint32(tsCustom.tableHasher(noescape(unsafe.Pointer(&p2)), 7)), p2, 2, 0)
	var lsCustom lrushard[customPair, int]
	lsCustom.Init(1, getRuntimeHasher[customPair](), 7)
	lsCustom.Set(uint32(lsCustom.tableHasher(noescape(unsafe.Pointer(&p1)), 7)), p1, 1)
	lsCustom.Set(uint32(lsCustom.tableHasher(noescape(unsafe.Pointer(&p2)), 7)), p2, 2)
	lsCustom.SetIfAbsent(uint32(lsCustom.tableHasher(noescape(unsafe.Pointer(&p1)), 7)), p1, 3)
	lsCustom.SetIfAbsent(uint32(lsCustom.tableHasher(noescape(unsafe.Pointer(&p1)), 7)), p1, 3)
}

func TestConcurrentSingleShardRaceAndSpinlock(t *testing.T) {
	lruC := NewLRUCache[string, int](16, WithShards[string, int](1))
	ttlC := NewTTLCache[string, int](16, WithShards[string, int](1))
	bytesC := NewBytesCache(1, 16)

	keys := make([]string, 32)
	bkeys := make([][]byte, 32)
	for i := range keys {
		keys[i] = fmt.Sprintf("hot_key_%08d", i)
		bkeys[i] = []byte(keys[i])
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				k := keys[(id+i)%len(keys)]
				bk := bkeys[(id+i)%len(bkeys)]
				switch i % 7 {
				case 0:
					lruC.Set(k, i)
					ttlC.Set(k, i, time.Hour)
					bytesC.Set(bk, bk)
				case 1:
					lruC.SetIfAbsent(k, i)
					ttlC.SetIfAbsent(k, i, time.Hour)
					bytesC.SetIfAbsent(bk, bk)
				case 2:
					lruC.Delete(k)
					ttlC.Delete(k)
					bytesC.Delete(bk)
				case 3:
					lruC.Peek(keys[0])
					ttlC.Peek(keys[0])
					bytesC.Peek(bkeys[0])
				default:
					lruC.Get(keys[0])
					ttlC.Get(keys[0])
					bytesC.Get(bkeys[0])
				}
			}
		}(g)
	}
	wg.Wait()

	if lruC.Stats().GetCalls == 0 || ttlC.Stats().GetCalls == 0 || bytesC.Stats().GetCalls == 0 {
		t.Fatal("expected non-zero stats after concurrent stress test")
	}
}
