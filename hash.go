// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"math/bits"
	"unsafe"
)

const (
	hashKindCustom uint8 = 0
	hashKindString uint8 = 1
	hashKindUint32 uint8 = 2
	hashKindUint64 uint8 = 3
)

func detectHashKind[K comparable]() uint8 {
	var zero K
	switch any(zero).(type) {
	case string:
		return hashKindString
	case int32, uint32:
		return hashKindUint32
	case int64, uint64:
		return hashKindUint64
	case int, uint, uintptr:
		return hashKindUint32 + uint8(unsafe.Sizeof(zero)>>3)
	default:
		return hashKindCustom
	}
}

func getFastHasher[K comparable](kind uint8) func(key unsafe.Pointer, seed uintptr) uintptr {
	switch kind {
	case hashKindString:
		return func(key unsafe.Pointer, seed uintptr) uintptr {
			return uintptr(hashString(*(*string)(key), uint64(seed)))
		}
	case hashKindUint64:
		return func(key unsafe.Pointer, seed uintptr) uintptr {
			hi, lo := bits.Mul64(*(*uint64)(key)^uint64(seed), wyhash__wyp0)
			return uintptr(uint32(hi ^ lo))
		}
	case hashKindUint32:
		return func(key unsafe.Pointer, seed uintptr) uintptr {
			hi, lo := bits.Mul64(uint64(*(*uint32)(key))^uint64(seed), wyhash__wyp0)
			return uintptr(uint32(hi ^ lo))
		}
	default:
		return getRuntimeHasher[K]()
	}
}

func hashString(s string, seed uint64) uint32 {
	if h, ok := hashStringFast(s, seed); ok {
		return h
	}
	return hashStringSlow(s, seed)
}

func hashStringFast(s string, seed uint64) (uint32, bool) {
	n := len(s)
	if uint(n-8) <= 8 {
		p := unsafe.Pointer(unsafe.StringData(s))
		a := (wyhash__wyr8(p) ^ seed) | 1
		b := wyhash__wyr8(unsafe.Add(p, n-8)) ^ (seed ^ wyhash__wyp1) ^ (uint64(n) << 56)
		hi, lo := bits.Mul64(a, b)
		return uint32(hi ^ lo), true
	}
	return 0, false
}

func hashStringSlow(s string, seed uint64) uint32 {
	n := len(s)
	if n == 0 {
		hi, lo := bits.Mul64(seed^wyhash__wyp0, wyhash__wyp1)
		return uint32(hi ^ lo)
	}
	if n < 8 {
		p := unsafe.Pointer(unsafe.StringData(s))
		var a uint64
		if n >= 4 {
			a = wyhash__wyr4(p) | wyhash__wyr4(unsafe.Add(p, n-4))<<32
		} else {
			a = uint64(*(*byte)(p))<<16 | uint64(*(*byte)(unsafe.Add(p, n>>1)))<<8 | uint64(*(*byte)(unsafe.Add(p, n-1)))
		}
		hi, lo := bits.Mul64((a^seed^wyhash__wyp0)|1, uint64(n)^seed^wyhash__wyp1)
		return uint32(hi ^ lo)
	}
	return uint32(wyhash_hash(s, seed))
}

func hashUint64(k uint64, seed uint64) uint32 {
	hi, lo := bits.Mul64(k^seed, wyhash__wyp0)
	return uint32(hi ^ lo)
}

func hashUint32(k uint32, seed uint64) uint32 {
	hi, lo := bits.Mul64(uint64(k)^seed, wyhash__wyp0)
	return uint32(hi ^ lo)
}

func stringEqual(a, b string) bool {
	n := len(a)
	if n != len(b) {
		return false
	}
	pa := unsafe.Pointer(unsafe.StringData(a))
	pb := unsafe.Pointer(unsafe.StringData(b))
	if pa == pb {
		return true
	}
	if uint(n-8) <= 8 {
		return wyhash__wyr8(pa) == wyhash__wyr8(pb) &&
			wyhash__wyr8(unsafe.Add(pa, n-8)) == wyhash__wyr8(unsafe.Add(pb, n-8))
	}
	return a == b
}

func bytesEqual(a, b []byte) bool {
	n := len(a)
	if n != len(b) {
		return false
	}
	pa := unsafe.Pointer(unsafe.SliceData(a))
	pb := unsafe.Pointer(unsafe.SliceData(b))
	if pa == pb {
		return true
	}
	if uint(n-8) <= 8 {
		return wyhash__wyr8(pa) == wyhash__wyr8(pb) &&
			wyhash__wyr8(unsafe.Add(pa, n-8)) == wyhash__wyr8(unsafe.Add(pb, n-8))
	}
	return string(a) == string(b)
}
