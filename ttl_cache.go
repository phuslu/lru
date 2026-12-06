// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"context"
	"math/bits"
	"sync/atomic"
	"time"
	"unsafe"
)

// TTLCache implements LRU Cache with TTL functionality.
type TTLCache[K comparable, V any] struct {
	mask     uint32
	hashKind uint8
	_        [3]byte
	hasher   func(key unsafe.Pointer, seed uintptr) uintptr
	seed     uintptr
	_        [104]byte // pad read-only header to 128 bytes so shards[0] is cache-line aligned

	shards  [shardCount]ttlshard[K, V]
	hotGets [64]hotCounter

	_      [128]byte // keep singleflight off shard and counter cache lines
	loader func(ctx context.Context, key K) (value V, ttl time.Duration, err error)
	group  singleflightGroup[K, V]
}

// NewTTLCache creates lru cache with size capacity.
func NewTTLCache[K comparable, V any](size int, options ...Option[K, V]) *TTLCache[K, V] {
	clocking()

	j := -1
	autoShards := true
	for i, o := range options {
		if so, ok := o.(*shardsOption[K, V]); ok {
			j = i
			autoShards = so.count == 0
		}
	}
	switch {
	case j < 0:
		options = append([]Option[K, V]{WithShards[K, V](0)}, options...)
	case j > 0:
		options[0], options[j] = options[j], options[0]
	}

	c := new(TTLCache[K, V])
	for _, o := range options {
		o.applyToTTLCache(c)
	}

	if c.hasher == nil {
		c.hashKind = detectHashKind[K]()
		c.hasher = getFastHasher[K](c.hashKind)
	}
	if c.seed == 0 {
		c.seed = uintptr(fastrand64())
	}

	// When auto-calculating shard count, cap it so each shard has a
	// meaningful minimum size. Without this, small caches on many-core
	// machines would end up with 1-entry shards, making LRU eviction
	// effectively useless.
	const minShardSize = 16
	if autoShards {
		if maxShards := nextPowOf2(uint32((size + minShardSize - 1) / minShardSize)); maxShards < 1 {
			c.mask = 0
		} else if c.mask+1 > maxShards {
			c.mask = maxShards - 1
		}
	}

	// pre-alloc lists, links, and tables for compactness
	shardsize := (uint32(size) + c.mask) / (c.mask + 1)
	shardlists := make([]ttlnode[K, V], (shardsize+1)*(c.mask+1))
	linkStride := (shardsize + 1 + 15) &^ 15
	shardlinks := make([]lruLink, linkStride*(c.mask+1))
	tablesize := ttlNewTableSize(uint32(shardsize))
	tablebuckets := make([]uint64, tablesize*(c.mask+1))
	for i := uint32(0); i <= c.mask; i++ {
		c.shards[i].list = shardlists[i*(shardsize+1) : (i+1)*(shardsize+1)]
		c.shards[i].links = &shardlinks[i*linkStride]
		c.shards[i].tableBuckets = tablebuckets[i*tablesize : (i+1)*tablesize]
		c.shards[i].Init(shardsize, c.hasher, c.seed)
		c.shards[i].hashKind = c.hashKind
	}

	return c
}

func (c *TTLCache[K, V]) matchHot(h *ttlhot[K, V], hash uint32, key K, checkExpiry bool) (value V, expires uint32, ok bool) {
	if h.hash != hash {
		return
	}
	if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
		if !stringEqual(*(*string)(noescape(unsafe.Pointer(&h.key))), *(*string)(noescape(unsafe.Pointer(&key)))) {
			return
		}
	} else if h.key != key {
		return
	}
	if checkExpiry {
		if h.expires != 0 && atomic.LoadUint32(&clock) >= h.expires {
			return
		}
		c.hotGets[hotStripe()].n.Add(1)
	}
	return h.value, h.expires, true
}

// Get returns value for key.
func (c *TTLCache[K, V]) Get(key K) (value V, ok bool) {
	var hash uint32
	if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
		ks := *(*string)(noescape(unsafe.Pointer(&key)))
		var fast bool
		if hash, fast = hashStringFast(ks, uint64(c.seed)); !fast {
			hash = hashStringSlow(ks, uint64(c.seed))
		}
	} else if unsafe.Sizeof(key) == 8 && c.hashKind == hashKindUint64 {
		hash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else if unsafe.Sizeof(key) == 4 && c.hashKind == hashKindUint32 {
		hash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else {
		hash = uint32(c.hasher(noescape(unsafe.Pointer(&key)), c.seed))
	}

	s := (*ttlshard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))
	if h := s.hot.Load(); h != nil {
		if v, _, hit := c.matchHot(h, hash, key, true); hit {
			return v, true
		}
	}

	s.mu.Lock()
	s.statsGetCalls++

	hdib := uint64(hash>>dibBitSize<<dibBitSize | 1)
	i := bits.RotateLeft32(hash, -shardBits)
	b0 := unsafe.Pointer(unsafe.SliceData(s.tableBuckets))
	l0 := unsafe.Pointer(unsafe.SliceData(s.list))
	mask := s.tableMask
	for {
		b := (*ttlbucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			index := b.index
			node := (*ttlnode[K, V])(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
			var match bool
			if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
				match = stringEqual(*(*string)(noescape(unsafe.Pointer(&node.key))), *(*string)(noescape(unsafe.Pointer(&key))))
			} else {
				match = node.key == key
			}
			if match {
				if expires := node.expires; expires == 0 {
					value = node.value
					k0 := unsafe.Pointer(s.links)
					root := (*lruLink)(k0)
					rootNext := root.next
					if rootNext != index {
						linki := (*lruLink)(unsafe.Add(k0, uintptr(index)*8))
						prev, next := linki.prev, linki.next
						((*lruLink)(unsafe.Add(k0, uintptr(prev)*8))).next = next
						((*lruLink)(unsafe.Add(k0, uintptr(next)*8))).prev = prev
						linki.prev = 0
						linki.next = rootNext
						root.next = index
						((*lruLink)(unsafe.Add(k0, uintptr(rootNext)*8))).prev = index
						s.hotStreak = 0
						if s.hasHot {
							s.clearHotSlow()
						}
					} else if !s.hasHot {
						s.promoteHot(hash, 0, node.key, value)
					}
					s.mu.Unlock()
					return value, true
				} else if now := atomic.LoadUint32(&clock); now < expires {
					if s.sliding {
						node.expires = now + node.ttl
					}
					value = node.value
					k0 := unsafe.Pointer(s.links)
					root := (*lruLink)(k0)
					rootNext := root.next
					if rootNext != index {
						linki := (*lruLink)(unsafe.Add(k0, uintptr(index)*8))
						prev, next := linki.prev, linki.next
						((*lruLink)(unsafe.Add(k0, uintptr(prev)*8))).next = next
						((*lruLink)(unsafe.Add(k0, uintptr(next)*8))).prev = prev
						linki.prev = 0
						linki.next = rootNext
						root.next = index
						((*lruLink)(unsafe.Add(k0, uintptr(rootNext)*8))).prev = index
						s.hotStreak = 0
						if s.hasHot {
							s.clearHotSlow()
						}
					} else if !s.hasHot && !s.sliding {
						s.promoteHot(hash, expires, node.key, value)
					}
					s.mu.Unlock()
					return value, true
				} else {
					s.hotStreak = 0
					if s.hasHot {
						s.clearHotSlow()
					}
					s.listMoveToBack(index)
					node.value = value
					s.tableDeleteIndex(hash, index)
					s.statsMisses++
					s.mu.Unlock()
					return
				}
			}
		}
		if b.hdib&maxDIB < uint32(hdib)&maxDIB {
			s.statsMisses++
			s.mu.Unlock()
			return
		}
		i++
		hdib++
	}
}

// GetOrLoad returns value for key, call loader function by singleflight if value was not in cache.
func (c *TTLCache[K, V]) GetOrLoad(ctx context.Context, key K, loader func(context.Context, K) (V, time.Duration, error)) (value V, err error, ok bool) {
	var hash uint32
	if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
		ks := *(*string)(noescape(unsafe.Pointer(&key)))
		var fast bool
		if hash, fast = hashStringFast(ks, uint64(c.seed)); !fast {
			hash = hashStringSlow(ks, uint64(c.seed))
		}
	} else if unsafe.Sizeof(key) == 8 && c.hashKind == hashKindUint64 {
		hash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else if unsafe.Sizeof(key) == 4 && c.hashKind == hashKindUint32 {
		hash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else {
		hash = uint32(c.hasher(noescape(unsafe.Pointer(&key)), c.seed))
	}
	s := (*ttlshard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))
	if h := s.hot.Load(); h != nil {
		if v, _, hit := c.matchHot(h, hash, key, true); hit {
			return v, nil, true
		}
	}
	value, ok = s.Get(hash, key)
	if !ok {
		if loader == nil {
			loader = c.loader
		}
		if loader == nil {
			err = ErrLoaderIsNil
			return
		}
		value, err, ok = c.group.Do(key, func() (V, error) {
			v, ttl, err := loader(ctx, key)
			if err != nil {
				return v, err
			}
			s.Set(hash, key, v, ttl)
			return v, nil
		})
	}
	return
}

// Peek returns value and expires nanoseconds for key, but does not modify its recency.
func (c *TTLCache[K, V]) Peek(key K) (value V, expires int64, ok bool) {
	var hash uint32
	if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
		ks := *(*string)(noescape(unsafe.Pointer(&key)))
		var fast bool
		if hash, fast = hashStringFast(ks, uint64(c.seed)); !fast {
			hash = hashStringSlow(ks, uint64(c.seed))
		}
	} else if unsafe.Sizeof(key) == 8 && c.hashKind == hashKindUint64 {
		hash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else if unsafe.Sizeof(key) == 4 && c.hashKind == hashKindUint32 {
		hash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else {
		hash = uint32(c.hasher(noescape(unsafe.Pointer(&key)), c.seed))
	}
	s := (*ttlshard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))
	if h := s.hot.Load(); h != nil {
		if v, e, hit := c.matchHot(h, hash, key, false); hit {
			if e > 0 {
				expires = (int64(e) + clockBase) * int64(time.Second)
			}
			return v, expires, true
		}
	}
	s.mu.Lock()
	hdib := uint64(hash>>dibBitSize<<dibBitSize | 1)
	i := bits.RotateLeft32(hash, -shardBits)
	b0 := unsafe.Pointer(unsafe.SliceData(s.tableBuckets))
	l0 := unsafe.Pointer(unsafe.SliceData(s.list))
	mask := s.tableMask
	for {
		b := (*ttlbucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			node := (*ttlnode[K, V])(unsafe.Add(l0, uintptr(b.index)*unsafe.Sizeof(s.list[0])))
			var match bool
			if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
				match = stringEqual(*(*string)(noescape(unsafe.Pointer(&node.key))), *(*string)(noescape(unsafe.Pointer(&key))))
			} else {
				match = node.key == key
			}
			if match {
				value = node.value
				if e := node.expires; e > 0 {
					expires = (int64(e) + clockBase) * int64(time.Second)
				}
				s.mu.Unlock()
				return value, expires, true
			}
		}
		if b.hdib&maxDIB < uint32(hdib)&maxDIB {
			s.mu.Unlock()
			return
		}
		i++
		hdib++
	}
}

// Set inserts key value pair and returns previous value.
func (c *TTLCache[K, V]) Set(key K, value V, ttl time.Duration) (prev V, replaced bool) {
	var hash uint32
	if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
		ks := *(*string)(noescape(unsafe.Pointer(&key)))
		var fast bool
		if hash, fast = hashStringFast(ks, uint64(c.seed)); !fast {
			hash = hashStringSlow(ks, uint64(c.seed))
		}
	} else if unsafe.Sizeof(key) == 8 && c.hashKind == hashKindUint64 {
		hash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else if unsafe.Sizeof(key) == 4 && c.hashKind == hashKindUint32 {
		hash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else {
		hash = uint32(c.hasher(noescape(unsafe.Pointer(&key)), c.seed))
	}
	s := (*ttlshard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))

	s.mu.Lock()
	s.statsSetCalls++
	s.hotStreak = 0
	if s.hasHot {
		s.clearHotSlow()
	}

	hdib := uint64(hash>>dibBitSize<<dibBitSize | 1)
	i := bits.RotateLeft32(hash, -shardBits)
	b0 := unsafe.Pointer(unsafe.SliceData(s.tableBuckets))
	l0 := unsafe.Pointer(unsafe.SliceData(s.list))
	mask := s.tableMask
	for {
		b := (*ttlbucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			index := b.index
			node := (*ttlnode[K, V])(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
			var match bool
			if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
				match = stringEqual(*(*string)(noescape(unsafe.Pointer(&node.key))), *(*string)(noescape(unsafe.Pointer(&key))))
			} else {
				match = node.key == key
			}
			if match {
				prev = node.value
				s.listMoveToFront(index)
				node.value = value
				if ttl > 0 {
					node.ttl = uint32(uint64(ttl) / uint64(time.Second))
					node.expires = atomic.LoadUint32(&clock) + node.ttl
				} else {
					node.ttl = 0
					node.expires = 0
				}
				s.mu.Unlock()
				return prev, true
			}
		}
		if b.hdib&maxDIB < uint32(hdib)&maxDIB {
			break
		}
		i++
		hdib++
	}

	index := s.links.prev
	node := (*ttlnode[K, V])(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
	prev = node.value

	if len(s.list)-1 < int(s.tableLength+1) {
		var ehash uint32
		if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
			es := *(*string)(noescape(unsafe.Pointer(&node.key)))
			var fast bool
			if ehash, fast = hashStringFast(es, uint64(c.seed)); !fast {
				ehash = hashStringSlow(es, uint64(c.seed))
			}
		} else if unsafe.Sizeof(key) == 8 && c.hashKind == hashKindUint64 {
			ehash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&node.key))), uint64(c.seed))
		} else if unsafe.Sizeof(key) == 4 && c.hashKind == hashKindUint32 {
			ehash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&node.key))), uint64(c.seed))
		} else {
			ehash = uint32(c.hasher(noescape(unsafe.Pointer(&node.key)), c.seed))
		}
		s.tableDeleteIndex(ehash, index)
	}

	node.key = key
	node.value = value
	if ttl > 0 {
		node.ttl = uint32(uint64(ttl) / uint64(time.Second))
		node.expires = atomic.LoadUint32(&clock) + node.ttl
	} else {
		node.ttl = 0
		node.expires = 0
	}
	s.tableInsert(hash, index)
	s.listMoveToFront(index)
	s.mu.Unlock()
	return prev, false
}

// SetIfAbsent inserts key value pair and returns previous value, if key is absent in the cache.
func (c *TTLCache[K, V]) SetIfAbsent(key K, value V, ttl time.Duration) (prev V, replaced bool) {
	var hash uint32
	if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
		ks := *(*string)(noescape(unsafe.Pointer(&key)))
		var fast bool
		if hash, fast = hashStringFast(ks, uint64(c.seed)); !fast {
			hash = hashStringSlow(ks, uint64(c.seed))
		}
	} else if unsafe.Sizeof(key) == 8 && c.hashKind == hashKindUint64 {
		hash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else if unsafe.Sizeof(key) == 4 && c.hashKind == hashKindUint32 {
		hash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else {
		hash = uint32(c.hasher(noescape(unsafe.Pointer(&key)), c.seed))
	}
	return (*ttlshard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0]))).SetIfAbsent(hash, key, value, ttl)
}

// Delete method deletes value associated with key and returns deleted value (or empty value if key was not in cache).
func (c *TTLCache[K, V]) Delete(key K) (prev V) {
	var hash uint32
	if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
		ks := *(*string)(noescape(unsafe.Pointer(&key)))
		var fast bool
		if hash, fast = hashStringFast(ks, uint64(c.seed)); !fast {
			hash = hashStringSlow(ks, uint64(c.seed))
		}
	} else if unsafe.Sizeof(key) == 8 && c.hashKind == hashKindUint64 {
		hash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else if unsafe.Sizeof(key) == 4 && c.hashKind == hashKindUint32 {
		hash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&key))), uint64(c.seed))
	} else {
		hash = uint32(c.hasher(noescape(unsafe.Pointer(&key)), c.seed))
	}
	return (*ttlshard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0]))).Delete(hash, key)
}

// Len returns number of cached nodes.
func (c *TTLCache[K, V]) Len() int {
	var n uint32
	for i := uint32(0); i <= c.mask; i++ {
		n += c.shards[i].Len()
	}
	return int(n)
}

// AppendKeys appends all keys to keys and return the keys.
func (c *TTLCache[K, V]) AppendKeys(keys []K) []K {
	now := atomic.LoadUint32(&clock)
	for i := uint32(0); i <= c.mask; i++ {
		keys = c.shards[i].AppendKeys(keys, now)
	}
	return keys
}

// Stats returns cache stats.
func (c *TTLCache[K, V]) Stats() (stats Stats) {
	for i := range c.hotGets {
		stats.GetCalls += c.hotGets[i].n.Load()
	}
	for i := uint32(0); i <= c.mask; i++ {
		s := &c.shards[i]
		s.mu.Lock()
		stats.EntriesCount += uint64(s.tableLength)
		stats.GetCalls += s.statsGetCalls
		stats.SetCalls += s.statsSetCalls
		stats.Misses += s.statsMisses
		s.mu.Unlock()
	}
	return
}
