// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"sync"
	"sync/atomic"
	"unsafe"
)

// bytesnode stores a cached key-value byte slice pair.
type bytesnode struct {
	key   []byte
	value []byte
}

type bytesbucket struct {
	hdib  uint32 // bitfield { hash:24 dib:8 }
	index uint32 // node index
}

type byteshot struct {
	hash  uint32
	key   []byte
	value []byte
}

// bytesshard is an LRU partition contains a list and a hash table.
type bytesshard struct {
	// Cache line 0 (bytes 0..63): mutated fields under mu.
	mu            sync.Mutex
	hasHot        bool
	hotStreak     uint8
	_             [2]byte
	tableMask     uint32
	tableLength   uint32
	statsGetCalls uint64
	statsMisses   uint64
	statsSetCalls uint64
	_             [16]byte

	// Cache line 1 (bytes 64..127): read-only slice headers/pointers and lock-free hot pointer.
	hot          atomic.Pointer[byteshot]
	links        *lruLink
	tableBuckets []uint64 // []bytesbucket
	list         []bytesnode
}

func (s *bytesshard) Init(size uint32) {
	s.listInit(size)
	s.tableInit(size)
}

func (s *bytesshard) clearHotSlow() {
	s.hot.Store(nil)
	s.hasHot = false
}

func (s *bytesshard) promoteHot(hash uint32, key []byte, value []byte) {
	s.hotStreak++
	if s.hotStreak >= 8 {
		s.hot.Store(&byteshot{hash: hash, key: key, value: value})
		s.hasHot = true
	}
}

func (s *bytesshard) Get(hash uint32, key []byte) (value []byte, ok bool) {
	s.mu.Lock()

	s.statsGetCalls++

	if index, exists := s.tableGet(hash, key); exists {
		value = (*bytesnode)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0]))).value
		if s.links.next != index {
			s.listMoveToFront(index)
			s.hotStreak = 0
			if s.hasHot {
				s.clearHotSlow()
			}
		} else if !s.hasHot {
			s.promoteHot(hash, key, value)
		}
		ok = true
	} else {
		s.statsMisses++
	}

	s.mu.Unlock()

	return
}

func (s *bytesshard) SetIfAbsent(hash uint32, key []byte, value []byte) (prev []byte, replaced bool) {
	s.mu.Lock()

	if index, exists := s.tableGet(hash, key); exists {
		prev = s.list[index].value
		s.mu.Unlock()
		return
	}

	s.statsSetCalls++
	s.hotStreak = 0
	if s.hasHot {
		s.clearHotSlow()
	}

	index := s.links.prev
	node := (*bytesnode)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0])))
	evictedValue := node.value
	if uint32(len(s.list)-1) <= s.tableLength {
		s.tableDeleteIndex(uint32(wyhashHashbytes(node.key, 0)), index)
	}

	node.key = key
	node.value = value
	s.tableInsert(hash, index)
	s.listMoveToFront(index)
	prev = evictedValue

	s.mu.Unlock()
	return
}

func (s *bytesshard) Set(hash uint32, key []byte, value []byte) (prev []byte, replaced bool) {
	s.mu.Lock()

	s.statsSetCalls++
	s.hotStreak = 0
	if s.hasHot {
		s.clearHotSlow()
	}

	if index, exists := s.tableGet(hash, key); exists {
		node := (*bytesnode)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0])))
		previousValue := node.value
		s.listMoveToFront(index)
		node.value = value
		prev = previousValue
		replaced = true

		s.mu.Unlock()
		return
	}

	index := s.links.prev
	node := (*bytesnode)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(s.list)), uintptr(index)*unsafe.Sizeof(s.list[0])))
	evictedValue := node.value
	if uint32(len(s.list)-1) <= s.tableLength {
		s.tableDeleteIndex(uint32(wyhashHashbytes(node.key, 0)), index)
	}

	node.key = key
	node.value = value
	s.tableInsert(hash, index)
	s.listMoveToFront(index)
	prev = evictedValue

	s.mu.Unlock()
	return
}

func (s *bytesshard) Delete(hash uint32, key []byte) (v []byte) {
	s.mu.Lock()

	if index, exists := s.tableDelete(hash, key); exists {
		s.hotStreak = 0
		if s.hasHot {
			s.clearHotSlow()
		}
		node := &s.list[index]
		value := node.value
		s.listMoveToBack(index)
		node.value = v
		v = value
	}

	s.mu.Unlock()

	return
}

func (s *bytesshard) Len() (n uint32) {
	s.mu.Lock()
	// inlining s.table_Len()
	n = s.tableLength
	s.mu.Unlock()

	return
}

func (s *bytesshard) AppendKeys(dst [][]byte) [][]byte {
	s.mu.Lock()
	for _, bucket := range s.tableBuckets {
		b := (*bytesbucket)(unsafe.Pointer(&bucket))
		if b.index == 0 {
			continue
		}
		dst = append(dst, s.list[b.index].key)
	}
	s.mu.Unlock()

	return dst
}
