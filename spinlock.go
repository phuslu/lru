// Copyright 2023-2024 Phus Lu. All rights reserved.

package lru

import (
	"runtime"
	"sync/atomic"
)

type spinlock struct {
	state atomic.Uint32
}

func (l *spinlock) Lock() {
	if l.state.Swap(1) == 0 {
		return
	}
	l.lockSlow()
}

func (l *spinlock) lockSlow() {
	for i := 0; ; i++ {
		if l.state.Load() == 0 && l.state.CompareAndSwap(0, 1) {
			return
		}
		if i&63 == 63 {
			runtime.Gosched()
		}
	}
}

func (l *spinlock) Unlock() {
	l.state.Store(0)
}
