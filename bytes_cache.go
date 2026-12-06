// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"math/bits"
	"unsafe"
)

const bytesShardGroupSize = 4

type bytesShardGroup [bytesShardGroupSize]bytesshard

// BytesCache implements Bytes Cache with least recent used eviction policy.
type BytesCache struct {
	shards      []bytesshard
	shardGroups []*bytesShardGroup
	mask        uint32
	// Keep hot counters in a separate pointer-free allocation so they remain
	// cache-line aligned regardless of the BytesCache allocation size.
	hotGets *[64]hotCounter
}

// NewBytesCache creates bytes cache with size capacity.
func NewBytesCache(shards uint8, shardsize uint32) *BytesCache {
	c := new(BytesCache)
	c.hotGets = new([64]hotCounter)

	c.mask = nextPowOf2(uint32(shards)) - 1
	count := c.mask + 1
	if count <= bytesShardGroupSize {
		c.shards = make([]bytesshard, count)
	} else {
		// Pointer-containing heap objects larger than 512 bytes may receive an
		// allocation header that shifts the user pointer by 8 bytes. Four-shard
		// groups stay within the header-free size class and preserve 64-byte
		// cache-line alignment for every shard.
		c.shardGroups = make([]*bytesShardGroup, count/bytesShardGroupSize)
		for i := range c.shardGroups {
			c.shardGroups[i] = new(bytesShardGroup)
		}
	}

	// pre-alloc lists, links, and tables for compactness
	shardlists := make([]bytesnode, (shardsize+1)*count)
	linkStride := (shardsize + 1 + 15) &^ 15
	shardlinks := make([]lruLink, linkStride*count)
	tablesize := bytesNewTableSize(shardsize)
	tablebuckets := make([]uint64, tablesize*count)
	for i := uint32(0); i <= c.mask; i++ {
		s := c.shard(i)
		s.list = shardlists[i*(shardsize+1) : (i+1)*(shardsize+1)]
		s.links = &shardlinks[i*linkStride]
		s.tableBuckets = tablebuckets[i*tablesize : (i+1)*tablesize]
		s.Init(shardsize)
	}

	return c
}

func (c *BytesCache) shard(i uint32) *bytesshard {
	if c.shards != nil {
		return &c.shards[i]
	}
	return &c.shardGroups[i/bytesShardGroupSize][i%bytesShardGroupSize]
}

func (c *BytesCache) matchHot(h *byteshot, hash uint32, key []byte, countStat bool) (value []byte, ok bool) {
	if h.hash != hash || !bytesEqual(h.key, key) {
		return nil, false
	}
	if countStat {
		c.hotGets[hotStripe()].n.Add(1)
	}
	return h.value, true
}

// Get returns value for key.
func (c *BytesCache) Get(key []byte) (value []byte, ok bool) {
	var h64 uint64
	if n := len(key); uint(n-8) <= 8 {
		h64 = hashBytes8To16(key)
	} else if uint(n-4) < 4 {
		h64 = hashBytes4To7(key)
	} else {
		h64 = wyhashHashbytesSlow(key, 0)
	}
	hash := uint32(h64)
	s := c.shard(hash & c.mask)
	if h := s.hot.Load(); h != nil {
		if v, hit := c.matchHot(h, hash, key, true); hit {
			return v, true
		}
	}

	s.mu.Lock()
	s.statsGetCalls++

	hdib := uint64(hash>>dibBitSize<<dibBitSize | 1)
	i := hash >> dibBitSize
	b0 := unsafe.Pointer(unsafe.SliceData(s.tableBuckets))
	l0 := unsafe.Pointer(unsafe.SliceData(s.list))
	mask := s.tableMask
	for {
		b := (*bytesbucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			index := b.index
			node := (*bytesnode)(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
			if bytesEqual(node.key, key) {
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

// Peek returns value, but does not modify its recency.
func (c *BytesCache) Peek(key []byte) (value []byte, ok bool) {
	var h64 uint64
	if n := len(key); uint(n-8) <= 8 {
		h64 = hashBytes8To16(key)
	} else if uint(n-4) < 4 {
		h64 = hashBytes4To7(key)
	} else {
		h64 = wyhashHashbytesSlow(key, 0)
	}
	hash := uint32(h64)
	s := c.shard(hash & c.mask)
	if h := s.hot.Load(); h != nil {
		if v, hit := c.matchHot(h, hash, key, false); hit {
			return v, true
		}
	}
	s.mu.Lock()
	hdib := uint64(hash>>dibBitSize<<dibBitSize | 1)
	i := hash >> dibBitSize
	b0 := unsafe.Pointer(unsafe.SliceData(s.tableBuckets))
	l0 := unsafe.Pointer(unsafe.SliceData(s.list))
	mask := s.tableMask
	for {
		b := (*bytesbucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			node := (*bytesnode)(unsafe.Add(l0, uintptr(b.index)*unsafe.Sizeof(s.list[0])))
			if bytesEqual(node.key, key) {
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
func (c *BytesCache) Set(key []byte, value []byte) (prev []byte, replaced bool) {
	var h64 uint64
	if n := len(key); uint(n-8) <= 8 {
		h64 = hashBytes8To16(key)
	} else if uint(n-4) < 4 {
		h64 = hashBytes4To7(key)
	} else {
		h64 = wyhashHashbytesSlow(key, 0)
	}
	hash := uint32(h64)
	s := c.shard(hash & c.mask)

	s.mu.Lock()
	s.statsSetCalls++
	s.hotStreak = 0
	if s.hasHot {
		s.clearHotSlow()
	}

	hdib := uint64(hash>>dibBitSize<<dibBitSize | 1)
	i := hash >> dibBitSize
	b0 := unsafe.Pointer(unsafe.SliceData(s.tableBuckets))
	l0 := unsafe.Pointer(unsafe.SliceData(s.list))
	mask := s.tableMask
	for {
		b := (*bytesbucket)(unsafe.Add(b0, uintptr(i&mask)*8))
		if uint64(b.hdib) == hdib {
			index := b.index
			node := (*bytesnode)(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
			if bytesEqual(node.key, key) {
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
	node := (*bytesnode)(unsafe.Add(l0, uintptr(index)*unsafe.Sizeof(s.list[0])))
	prev = node.value
	if uint32(len(s.list)-1) <= s.tableLength {
		var eh64 uint64
		if en := len(node.key); uint(en-8) <= 8 {
			eh64 = hashBytes8To16(node.key)
		} else if uint(en-4) < 4 {
			eh64 = hashBytes4To7(node.key)
		} else {
			eh64 = wyhashHashbytesSlow(node.key, 0)
		}
		s.tableDeleteIndex(uint32(eh64), index)
	}

	node.key = key
	node.value = value
	s.tableInsert(hash, index)
	s.listMoveToFront(index)
	s.mu.Unlock()
	return prev, false
}

// SetIfAbsent inserts key value pair and returns previous value, if key is absent in the cache.
func (c *BytesCache) SetIfAbsent(key []byte, value []byte) (prev []byte, replaced bool) {
	hash := uint32(wyhashHashbytes(key, 0))
	return c.shard(hash&c.mask).SetIfAbsent(hash, key, value)
}

// Delete method deletes value associated with key and returns deleted value (or empty value if key was not in cache).
func (c *BytesCache) Delete(key []byte) (prev []byte) {
	hash := uint32(wyhashHashbytes(key, 0))
	return c.shard(hash&c.mask).Delete(hash, key)
}

// Len returns number of cached nodes.
func (c *BytesCache) Len() int {
	var n uint32
	for i := uint32(0); i <= c.mask; i++ {
		n += c.shard(i).Len()
	}
	return int(n)
}

// AppendKeys appends all keys to keys and return the keys.
func (c *BytesCache) AppendKeys(keys [][]byte) [][]byte {
	for i := uint32(0); i <= c.mask; i++ {
		keys = c.shard(i).AppendKeys(keys)
	}
	return keys
}

// Stats returns cache stats.
func (c *BytesCache) Stats() (stats Stats) {
	for i := range c.hotGets {
		stats.GetCalls += c.hotGets[i].n.Load()
	}
	for i := uint32(0); i <= c.mask; i++ {
		s := c.shard(i)
		s.mu.Lock()
		stats.EntriesCount += uint64(s.tableLength)
		stats.GetCalls += s.statsGetCalls
		stats.SetCalls += s.statsSetCalls
		stats.Misses += s.statsMisses
		s.mu.Unlock()
	}
	return
}

func hashBytes8To16(data []byte) uint64 {
	n := len(data)
	p := unsafe.Pointer(unsafe.SliceData(data))
	a := (*(*uint64)(p) ^ wyhash__wyp0) | 1
	b := *(*uint64)(unsafe.Add(p, n-8)) ^ wyhash__wyp1 ^ (uint64(n) << 56)
	hi, lo := bits.Mul64(a, b)
	return hi ^ lo
}

func hashBytes4To7(data []byte) uint64 {
	n := len(data)
	p := unsafe.Pointer(unsafe.SliceData(data))
	a := (uint64(*(*uint32)(p)) | uint64(*(*uint32)(unsafe.Add(p, n-4)))<<32) ^ wyhash__wyp0
	hi, lo := bits.Mul64(a|1, uint64(n)^wyhash__wyp1)
	return hi ^ lo
}

func wyhashHashbytes(data []byte, seed uint64) uint64 {
	n := len(data)
	if seed == 0 {
		if uint(n-8) <= 8 {
			return hashBytes8To16(data)
		}
		if uint(n-4) < 4 {
			return hashBytes4To7(data)
		}
	}
	return wyhashHashbytesSlow(data, seed)
}

func wyhashHashbytesSlow(data []byte, seed uint64) uint64 {
	n := len(data)
	if n == 0 {
		return seed
	}
	if uint(n-8) <= 8 {
		p := unsafe.Pointer(unsafe.SliceData(data))
		a := (*(*uint64)(p) ^ seed ^ wyhash__wyp0) | 1
		b := *(*uint64)(unsafe.Add(p, n-8)) ^ seed ^ wyhash__wyp1 ^ (uint64(n) << 56)
		hi, lo := bits.Mul64(a, b)
		return hi ^ lo
	}
	if n < 8 {
		p := unsafe.Pointer(unsafe.SliceData(data))
		var a uint64
		if n >= 4 {
			a = uint64(*(*uint32)(p)) | uint64(*(*uint32)(unsafe.Add(p, n-4)))<<32
		} else {
			a = uint64(*(*byte)(p))<<16 | uint64(*(*byte)(unsafe.Add(p, n>>1)))<<8 | uint64(*(*byte)(unsafe.Add(p, n-1)))
		}
		hi, lo := bits.Mul64((a^seed^wyhash__wyp0)|1, uint64(n)^seed^wyhash__wyp1)
		return hi ^ lo
	}
	return wyhash_hash(*(*string)(unsafe.Pointer(&data)), seed)
}
