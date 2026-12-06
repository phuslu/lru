// Copyright 2023-2024 Phus Lu. All rights reserved.

// Package lru implements cache with least recent used eviction policy.
package lru

import (
	"context"
	"math/bits"
	"unsafe"
)

// LRUCache implements LRU Cache with least recent used eviction policy.
type LRUCache[K comparable, V any] struct {
	mask     uint32
	hashKind uint8
	_        [3]byte
	hasher   func(key unsafe.Pointer, seed uintptr) uintptr
	seed     uintptr
	_        [104]byte // pad read-only header to 128 bytes so shards[0] is cache-line aligned

	shards  [shardCount]lrushard[K, V]
	hotGets [64]hotCounter

	_      [128]byte // keep singleflight off shard and counter cache lines
	loader func(ctx context.Context, key K) (value V, err error)
	group  singleflightGroup[K, V]
}

// NewLRUCache creates lru cache with size capacity.
func NewLRUCache[K comparable, V any](size int, options ...Option[K, V]) *LRUCache[K, V] {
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

	c := new(LRUCache[K, V])
	for _, o := range options {
		o.applyToLRUCache(c)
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
	shardlists := make([]lrunode[K, V], (shardsize+1)*(c.mask+1))
	linkStride := (shardsize + 1 + 15) &^ 15
	shardlinks := make([]lruLink, linkStride*(c.mask+1))
	tablesize := lruNewTableSize(uint32(shardsize))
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

func (c *LRUCache[K, V]) matchHot(h *lruhot[K, V], hash uint32, key K, countStat bool) (value V, ok bool) {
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
	if countStat {
		c.hotGets[hotStripe()].n.Add(1)
	}
	return h.value, true
}

// Get returns value for key.
func (c *LRUCache[K, V]) Get(key K) (value V, ok bool) {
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

	s := (*lrushard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))
	if h := s.hot.Load(); h != nil {
		if v, hit := c.matchHot(h, hash, key, true); hit {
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
		b := (*lrubucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			index := b.index
			node := (*lrunode[K, V])(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
			var match bool
			if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
				match = stringEqual(*(*string)(noescape(unsafe.Pointer(&node.key))), *(*string)(noescape(unsafe.Pointer(&key))))
			} else {
				match = node.key == key
			}
			if match {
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
					s.promoteHot(hash, node.key, value)
				}
				s.mu.Unlock()
				return value, true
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
func (c *LRUCache[K, V]) GetOrLoad(ctx context.Context, key K, loader func(context.Context, K) (V, error)) (value V, err error, ok bool) {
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
	s := (*lrushard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))
	if h := s.hot.Load(); h != nil {
		if v, hit := c.matchHot(h, hash, key, true); hit {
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
			v, err := loader(ctx, key)
			if err != nil {
				return v, err
			}
			s.Set(hash, key, v)
			return v, nil
		})
	}
	return
}

// Peek returns value, but does not modify its recency.
func (c *LRUCache[K, V]) Peek(key K) (value V, ok bool) {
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
	s := (*lrushard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))
	if h := s.hot.Load(); h != nil {
		if v, hit := c.matchHot(h, hash, key, false); hit {
			return v, true
		}
	}
	s.mu.Lock()
	hdib := uint64(hash>>dibBitSize<<dibBitSize | 1)
	i := bits.RotateLeft32(hash, -shardBits)
	b0 := unsafe.Pointer(unsafe.SliceData(s.tableBuckets))
	l0 := unsafe.Pointer(unsafe.SliceData(s.list))
	mask := s.tableMask
	for {
		b := (*lrubucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			node := (*lrunode[K, V])(unsafe.Add(l0, uintptr(b.index)*unsafe.Sizeof(s.list[0])))
			var match bool
			if unsafe.Sizeof(key) == unsafe.Sizeof("") && c.hashKind == hashKindString {
				match = stringEqual(*(*string)(noescape(unsafe.Pointer(&node.key))), *(*string)(noescape(unsafe.Pointer(&key))))
			} else {
				match = node.key == key
			}
			if match {
				value = node.value
				s.mu.Unlock()
				return value, true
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
func (c *LRUCache[K, V]) Set(key K, value V) (prev V, replaced bool) {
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
	s := (*lrushard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0])))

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
		b := (*lrubucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			index := b.index
			node := (*lrunode[K, V])(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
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
	node := (*lrunode[K, V])(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
	prev = node.value

	if uint32(len(s.list)-1) < s.tableLength+1 {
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
	s.tableInsert(hash, index)
	s.listMoveToFront(index)
	s.mu.Unlock()
	return prev, false
}

// SetIfAbsent inserts key value pair and returns previous value, if key is absent in the cache.
func (c *LRUCache[K, V]) SetIfAbsent(key K, value V) (prev V, replaced bool) {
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
	return (*lrushard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0]))).SetIfAbsent(hash, key, value)
}

// Delete method deletes value associated with key and returns deleted value (or empty value if key was not in cache).
func (c *LRUCache[K, V]) Delete(key K) (prev V) {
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
	return (*lrushard[K, V])(unsafe.Add(unsafe.Pointer(&c.shards[0]), uintptr(hash&c.mask)*unsafe.Sizeof(c.shards[0]))).Delete(hash, key)
}

// Len returns number of cached nodes.
func (c *LRUCache[K, V]) Len() int {
	var n uint32
	for i := uint32(0); i <= c.mask; i++ {
		n += c.shards[i].Len()
	}
	return int(n)
}

// AppendKeys appends all keys to keys and return the keys.
func (c *LRUCache[K, V]) AppendKeys(keys []K) []K {
	for i := uint32(0); i <= c.mask; i++ {
		keys = c.shards[i].AppendKeys(keys)
	}
	return keys
}

// Stats returns cache stats.
func (c *LRUCache[K, V]) Stats() (stats Stats) {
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
