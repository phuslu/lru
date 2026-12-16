package lru

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSpinlockContention(t *testing.T) {
	const (
		workers    = 8
		iterations = 200
	)

	var (
		lock       spinlock
		active     atomic.Int32
		completed  atomic.Int64
		violations atomic.Int32
		wg         sync.WaitGroup
	)

	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				lock.Lock()
				if active.Add(1) != 1 {
					violations.Add(1)
				}
				runtime.Gosched()
				active.Add(-1)
				lock.Unlock()
				completed.Add(1)
			}
		}()
	}
	wg.Wait()

	if got, want := violations.Load(), int32(0); got != want {
		t.Fatalf("mutual exclusion violated %d times", got)
	}
	if got, want := completed.Load(), int64(workers*iterations); got != want {
		t.Fatalf("completed %d critical sections, want %d", got, want)
	}
}

func TestSpinlockWakeMany(t *testing.T) {
	const workers = 64

	var lock spinlock
	lock.Lock()

	var started, active, violations atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			started.Add(1)
			lock.Lock()
			if active.Add(1) != 1 {
				violations.Add(1)
			}
			runtime.Gosched()
			active.Add(-1)
			lock.Unlock()
		}()
	}

	for started.Load() != workers {
		runtime.Gosched()
	}
	for i := 0; i < 100; i++ {
		runtime.Gosched()
	}
	lock.Unlock()
	wg.Wait()

	if got := violations.Load(); got != 0 {
		t.Fatalf("mutual exclusion violated %d times", got)
	}
}
