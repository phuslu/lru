// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"sync/atomic"
	"time"
	"unsafe"
)

// ttlnode stores a cached key-value pair with expiration metadata.
type ttlnode[K comparable, V any] struct {
	key     K
	expires uint32
	ttl     uint32
	value   V
}

type ttlbucket struct {
	hdib  uint32 // bitfield { hash:24 dib:8 }
	index uint32 // node index
}

type ttlhot[K comparable, V any] struct {
	hash    uint32
	expires uint32
	key     K
	value   V
}

// ttlshard is an LRU partition contains a list and a hash table.
type ttlshard[K comparable, V any] struct {
	// Cache line 0 (bytes 0..63): mutated fields under mu + cold eviction metadata.
	mu            spinlock
	hashKind      uint8
	sliding       bool
	hasHot        bool
	hotStreak     uint8
	tableMask     uint32
	tableLength   uint32
	statsGetCalls uint64
	statsMisses   uint64
	statsSetCalls uint64
	tableHasher   func(key unsafe.Pointer, seed uintptr) uintptr
	tableSeed     uintptr
	_             [8]byte

	// Cache line 1 (bytes 64..127): read-only slice headers/pointers and lock-free hot pointer.
	hot          atomic.Pointer[ttlhot[K, V]]
	links        *lruLink
	tableBuckets []uint64 // []ttlbucket
	list         []ttlnode[K, V]
}

func (s *ttlshard[K, V]) Init(size uint32, hasher func(key unsafe.Pointer, seed uintptr) uintptr, seed uintptr) {
	s.listInit(size)
	s.tableInit(size, hasher, seed)
}

func (s *ttlshard[K, V]) clearHotSlow() {
	s.hot.Store(nil)
	s.hasHot = false
}

func (s *ttlshard[K, V]) promoteHot(hash uint32, expires uint32, key K, value V) {
	s.hotStreak++
	if s.hotStreak >= 8 {
		s.hot.Store(&ttlhot[K, V]{hash: hash, expires: expires, key: key, value: value})
		s.hasHot = true
	}
}

func (s *ttlshard[K, V]) Get(hash uint32, key K) (value V, ok bool) {
	s.mu.Lock()

	s.statsGetCalls++

	if index, node, exists := s.tableGet(hash, key); exists {
		if expires := node.expires; expires == 0 {
			value = node.value
			if s.links.next != index {
				s.listMoveToFront(index)
				s.hotStreak = 0
				if s.hasHot {
					s.clearHotSlow()
				}
			} else if !s.hasHot {
				s.promoteHot(hash, 0, node.key, value)
			}
			ok = true
		} else if now := atomic.LoadUint32(&clock); now < expires {
			if s.sliding {
				node.expires = now + node.ttl
			}
			value = node.value
			if s.links.next != index {
				s.listMoveToFront(index)
				s.hotStreak = 0
				if s.hasHot {
					s.clearHotSlow()
				}
			} else if !s.hasHot && !s.sliding {
				s.promoteHot(hash, expires, node.key, value)
			}
			ok = true
		} else {
			s.hotStreak = 0
			if s.hasHot {
				s.clearHotSlow()
			}
			s.listMoveToBack(index)
			node.value = value
			s.tableDeleteIndex(hash, index)
			s.statsMisses++
		}
	} else {
		s.statsMisses++
	}

	s.mu.Unlock()

	return
}

func (s *ttlshard[K, V]) SetIfAbsent(hash uint32, key K, value V, ttl time.Duration) (prev V, replaced bool) {
	s.mu.Lock()

	if index, node, exists := s.tableGet(hash, key); exists {
		prev = node.value
		if node.expires == 0 {
			s.mu.Unlock()
			return
		}
		now := atomic.LoadUint32(&clock)
		if now < node.expires {
			s.mu.Unlock()
			return
		}

		s.statsSetCalls++
		s.hotStreak = 0
		if s.hasHot {
			s.clearHotSlow()
		}

		s.listMoveToFront(index)
		node.value = value
		if ttl > 0 {
			node.ttl = uint32(uint64(ttl) / uint64(time.Second))
			node.expires = now + node.ttl
		} else {
			node.ttl = 0
			node.expires = 0
		}
		replaced = true

		s.mu.Unlock()
		return
	}

	s.statsSetCalls++
	s.hotStreak = 0
	if s.hasHot {
		s.clearHotSlow()
	}

	index := s.links.prev
	node := (*ttlnode[K, V])(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0])))
	evictedValue := node.value
	if uint32(len(s.list)-1) <= s.tableLength {
		var ehash uint32
		if unsafe.Sizeof(key) == unsafe.Sizeof("") && s.hashKind == hashKindString {
			es := *(*string)(noescape(unsafe.Pointer(&node.key)))
			var fast bool
			if ehash, fast = hashStringFast(es, uint64(s.tableSeed)); !fast {
				ehash = hashStringSlow(es, uint64(s.tableSeed))
			}
		} else if unsafe.Sizeof(key) == 8 && s.hashKind == hashKindUint64 {
			ehash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&node.key))), uint64(s.tableSeed))
		} else if unsafe.Sizeof(key) == 4 && s.hashKind == hashKindUint32 {
			ehash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&node.key))), uint64(s.tableSeed))
		} else {
			ehash = uint32(s.tableHasher(noescape(unsafe.Pointer(&node.key)), s.tableSeed))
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
	prev = evictedValue

	s.mu.Unlock()
	return
}

func (s *ttlshard[K, V]) Set(hash uint32, key K, value V, ttl time.Duration) (prev V, replaced bool) {
	s.mu.Lock()

	s.statsSetCalls++
	s.hotStreak = 0
	if s.hasHot {
		s.clearHotSlow()
	}

	if index, node, exists := s.tableGet(hash, key); exists {
		previousValue := node.value
		s.listMoveToFront(index)
		node.value = value
		if ttl > 0 {
			node.ttl = uint32(uint64(ttl) / uint64(time.Second))
			node.expires = atomic.LoadUint32(&clock) + node.ttl
		} else {
			node.ttl = 0
			node.expires = 0
		}
		prev = previousValue
		replaced = true

		s.mu.Unlock()
		return
	}

	index := s.links.prev
	node := (*ttlnode[K, V])(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0])))
	evictedValue := node.value

	// delete the old key if the list is full, note that the list length is size+1
	if len(s.list)-1 < int(s.tableLength+1) {
		var ehash uint32
		if unsafe.Sizeof(key) == unsafe.Sizeof("") && s.hashKind == hashKindString {
			es := *(*string)(noescape(unsafe.Pointer(&node.key)))
			var fast bool
			if ehash, fast = hashStringFast(es, uint64(s.tableSeed)); !fast {
				ehash = hashStringSlow(es, uint64(s.tableSeed))
			}
		} else if unsafe.Sizeof(key) == 8 && s.hashKind == hashKindUint64 {
			ehash = hashUint64(*(*uint64)(noescape(unsafe.Pointer(&node.key))), uint64(s.tableSeed))
		} else if unsafe.Sizeof(key) == 4 && s.hashKind == hashKindUint32 {
			ehash = hashUint32(*(*uint32)(noescape(unsafe.Pointer(&node.key))), uint64(s.tableSeed))
		} else {
			ehash = uint32(s.tableHasher(noescape(unsafe.Pointer(&node.key)), s.tableSeed))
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
	prev = evictedValue

	s.mu.Unlock()
	return
}

func (s *ttlshard[K, V]) Delete(hash uint32, key K) (v V) {
	s.mu.Lock()

	if index, node, exists := s.tableDelete(hash, key); exists {
		s.hotStreak = 0
		if s.hasHot {
			s.clearHotSlow()
		}
		value := node.value
		s.listMoveToBack(index)
		node.value = v
		v = value
	}

	s.mu.Unlock()

	return
}

func (s *ttlshard[K, V]) Len() (n uint32) {
	s.mu.Lock()
	// inlining s.table_Len()
	n = s.tableLength
	s.mu.Unlock()

	return
}

func (s *ttlshard[K, V]) AppendKeys(dst []K, now uint32) []K {
	s.mu.Lock()
	for _, bucket := range s.tableBuckets {
		b := (*ttlbucket)(unsafe.Pointer(&bucket))
		if b.index == 0 {
			continue
		}
		node := &s.list[b.index]
		if expires := node.expires; expires == 0 || now <= expires {
			dst = append(dst, node.key)
		}
	}
	s.mu.Unlock()

	return dst
}
