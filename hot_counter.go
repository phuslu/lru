// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"sync/atomic"
	"unsafe"
)

type hotCounter struct {
	n atomic.Uint64
	_ [56]byte
}

func hotStripe() uintptr {
	var x uintptr
	h := uint64(uintptr(noescape(unsafe.Pointer(&x)))) >> 11
	return uintptr((h * 0x9e3779b97f4a7c15) >> 58)
}
