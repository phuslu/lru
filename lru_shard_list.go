// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"unsafe"
)

func (s *lrushard[K, V]) listInit(size uint32) {
	size += 1
	if len(s.list) == 0 {
		s.list = make([]lrunode[K, V], size)
	}
	if s.links == nil {
		links := make([]lruLink, size)
		s.links = unsafe.SliceData(links)
	}
	links := unsafe.Slice(s.links, size)
	for i := range links {
		links[i].next = uint32(i) + 1
		links[i].prev = uint32(i) - 1
	}
	links[0].prev = size - 1
	links[size-1].next = 0
}

func (s *lrushard[K, V]) listBack() uint32 {
	return s.links.prev
}

func (s *lrushard[K, V]) listMoveToFront(i uint32) {
	root := s.links
	rootNext := root.next
	if rootNext == i {
		return
	}
	base := unsafe.Pointer(root)
	linki := (*lruLink)(unsafe.Add(base, uintptr(i)*8))
	prev, next := linki.prev, linki.next
	((*lruLink)(unsafe.Add(base, uintptr(prev)*8))).next = next
	((*lruLink)(unsafe.Add(base, uintptr(next)*8))).prev = prev
	*linki = lruLink{next: rootNext}
	root.next = i
	((*lruLink)(unsafe.Add(base, uintptr(rootNext)*8))).prev = i
}

func (s *lrushard[K, V]) listMoveToBack(i uint32) {
	base := unsafe.Pointer(s.links)
	j := s.links.prev
	if i == j {
		return
	}

	linki := (*lruLink)(unsafe.Add(base, uintptr(i)*8))
	at := (*lruLink)(unsafe.Add(base, uintptr(j)*8))
	atNext := at.next

	prev, next := linki.prev, linki.next
	((*lruLink)(unsafe.Add(base, uintptr(prev)*8))).next = next
	((*lruLink)(unsafe.Add(base, uintptr(next)*8))).prev = prev

	linki.prev = j
	linki.next = atNext

	at.next = i
	((*lruLink)(unsafe.Add(base, uintptr(atNext)*8))).prev = i
}
