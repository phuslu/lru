// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"sync/atomic"
	"unsafe"
)

// lrunode stores a cached key-value pair.
type lrunode[K comparable, V any] struct {
	key   K
	value V
}

// lruLink stores the doubly-linked list neighbors separately from key-value payloads
// so recency updates stay dense in CPU cache without dirtying key/value cache lines.
type lruLink struct {
	next uint32
	prev uint32
}

type lrubucket struct {
	hdib  uint32 // bitfield { hash:24 dib:8 }
	index uint32 // node index
}

type lruhot[K comparable, V any] struct {
	hash  uint32
	key   K
	value V
}

// lrushard is an LRU partition contains a list and a hash table.
type lrushard[K comparable, V any] struct {
	// Cache line 0 (bytes 0..63): mutated fields under mu + cold eviction metadata.
	mu            spinlock
	hashKind      uint8
	hasHot        bool
	hotStreak     uint8
	_             byte
	tableMask     uint32
	tableLength   uint32
	statsGetCalls uint64
	statsMisses   uint64
	statsSetCalls uint64
	tableHasher   func(key unsafe.Pointer, seed uintptr) uintptr
	tableSeed     uintptr
	_             [8]byte

	// Cache line 1 (bytes 64..127): read-only slice headers/pointers and lock-free hot pointer.
	// Never written during normal Get/Set/Delete, so stays Shared (S) in L1 across all cores.
	hot          atomic.Pointer[lruhot[K, V]]
	links        *lruLink
	tableBuckets []uint64 // []lrubucket
	list         []lrunode[K, V]
}

func (s *lrushard[K, V]) Init(size uint32, hasher func(key unsafe.Pointer, seed uintptr) uintptr, seed uintptr) {
	s.listInit(size)
	s.tableInit(size, hasher, seed)
}

func (s *lrushard[K, V]) clearHotSlow() {
	s.hot.Store(nil)
	s.hasHot = false
}

func (s *lrushard[K, V]) promoteHot(hash uint32, key K, value V) {
	s.hotStreak++
	if s.hotStreak >= 8 {
		s.hot.Store(&lruhot[K, V]{hash: hash, key: key, value: value})
		s.hasHot = true
	}
}

func (s *lrushard[K, V]) Get(hash uint32, key K) (value V, ok bool) {
	s.mu.Lock()

	s.statsGetCalls++

	if index, node, exists := s.tableGet(hash, key); exists {
		value = node.value
		if s.links.next != index {
			s.listMoveToFront(index)
			s.hotStreak = 0
			if s.hasHot {
				s.clearHotSlow()
			}
		} else if !s.hasHot {
			s.promoteHot(hash, node.key, value)
		}
		ok = true
	} else {
		s.statsMisses++
	}

	s.mu.Unlock()

	return
}

func (s *lrushard[K, V]) SetIfAbsent(hash uint32, key K, value V) (prev V, replaced bool) {
	s.mu.Lock()

	if _, node, exists := s.tableGet(hash, key); exists {
		prev = node.value
		s.mu.Unlock()
		return
	}

	s.statsSetCalls++
	s.hotStreak = 0
	if s.hasHot {
		s.clearHotSlow()
	}

	index := s.links.prev
	node := (*lrunode[K, V])(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0])))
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
	s.tableInsert(hash, index)
	s.listMoveToFront(index)
	prev = evictedValue

	s.mu.Unlock()
	return
}

func (s *lrushard[K, V]) Set(hash uint32, key K, value V) (prev V, replaced bool) {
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
		prev = previousValue
		replaced = true

		s.mu.Unlock()
		return
	}

	index := s.links.prev
	node := (*lrunode[K, V])(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0])))
	evictedValue := node.value

	// delete the old key if the list is full, note that the list length is size+1
	if uint32(len(s.list)-1) < s.tableLength+1 {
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
	s.tableInsert(hash, index)
	s.listMoveToFront(index)
	prev = evictedValue

	s.mu.Unlock()
	return
}

func (s *lrushard[K, V]) Delete(hash uint32, key K) (v V) {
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

func (s *lrushard[K, V]) Len() (n uint32) {
	s.mu.Lock()
	// inlining s.table_Len()
	n = s.tableLength
	s.mu.Unlock()

	return
}

func (s *lrushard[K, V]) AppendKeys(dst []K) []K {
	s.mu.Lock()
	for _, bucket := range s.tableBuckets {
		b := (*lrubucket)(unsafe.Pointer(&bucket))
		if b.index == 0 {
			continue
		}
		dst = append(dst, s.list[b.index].key)
	}
	s.mu.Unlock()

	return dst
}
