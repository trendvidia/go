// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus_test

import (
	"bytes"
	"fmt"
	"goplus"
	"internal/bytealg"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

// onGoroutine runs f on a new goroutine, a guest's if guest is set, and
// waits for it.
func onGoroutine(guest bool, f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		goplus.SetNoTinyAlloc(guest)
		f()
	}()
	<-done
}

var guestSink []unsafe.Pointer

// guestAllocs are allocations of every shape the allocator treats apart:
// the tiny allocator's sizes, the size-specialised functions (up to 80
// bytes), the generic small path with and without a malloc header, and
// large objects.
var guestAllocs = []struct {
	name  string
	size  uintptr // bytes requested
	alloc func() unsafe.Pointer
}{
	{"noscan8", 8, func() unsafe.Pointer { return unsafe.Pointer(new([8]byte)) }},
	{"noscan48", 48, func() unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(make([]byte, 48))) }},
	{"noscan200", 200, func() unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(make([]byte, 200))) }},
	{"scan16", 2 * ptrSize, func() unsafe.Pointer { return unsafe.Pointer(new(struct{ p, q *int })) }},
	{"scan200", 25 * ptrSize, func() unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(make([]*int, 25))) }},
	{"scanHeader", 128 * ptrSize, func() unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(make([]*int, 128))) }},
	{"largeNoscan", 100 << 10, func() unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(make([]byte, 100<<10))) }},
	{"largeScan", 20000 * ptrSize, func() unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(make([]*int, 20000))) }},
}

// checkGuest checks ObjectGuest for p, the start of an n-byte object.
func checkGuest(t *testing.T, what string, p unsafe.Pointer, n uintptr, want bool) {
	t.Helper()
	base, size, noPtrs, guest, ok := goplus.ObjectGuest(p)
	if !ok || guest != want {
		t.Errorf("%s: ObjectGuest(%p) = (%p, %d, %v, %v, %v), want guest %v, ok true",
			what, p, base, size, noPtrs, guest, ok, want)
		return
	}
	// The extent and the pointer bit are ObjectPointerFree's.
	b2, s2, n2, ok2 := goplus.ObjectPointerFree(p)
	if b2 != base || s2 != size || n2 != noPtrs || !ok2 {
		t.Errorf("%s: ObjectGuest(%p) = (%p, %d, %v), ObjectPointerFree = (%p, %d, %v, %v)",
			what, p, base, size, noPtrs, b2, s2, n2, ok2)
	}
	// Every byte of the object is the same object's. (Not of a large
	// object's slot: a pointer past the size requested is in no object,
	// see go.dev/issue/74288.)
	if b, s, _, g, ok := goplus.ObjectGuest(unsafe.Add(p, n-1)); g != want || b != base {
		t.Errorf("%s: ObjectGuest(last byte of %p) = (%p, %d, guest %v, ok %v), want (%p, %d, guest %v, ok true)",
			what, p, b, s, g, ok, base, size, want)
	}
}

func TestObjectGuest(t *testing.T) {
	for _, a := range guestAllocs {
		for _, guest := range []bool{true, false} {
			var p unsafe.Pointer
			onGoroutine(guest, func() { p = a.alloc() })
			checkGuest(t, fmt.Sprintf("%s guest=%v", a.name, guest), p, a.size, guest)
			runtime.KeepAlive(p)
		}
	}
	// Goroutines a guest starts are the guest's.
	var p unsafe.Pointer
	onGoroutine(true, func() { onGoroutine(true, func() {}); p = guestAllocs[1].alloc() })
	checkGuest(t, "inherited", p, guestAllocs[1].size, true)

	// Outside the heap there is no object to ask about.
	var local [4]byte
	if _, _, _, g, ok := goplus.ObjectGuest(unsafe.Pointer(&local)); ok || g {
		t.Errorf("ObjectGuest(stack) = guest %v, ok %v, want false, false", g, ok)
	}
	if _, _, _, g, ok := goplus.ObjectGuest(nil); ok || g {
		t.Errorf("ObjectGuest(nil) = guest %v, ok %v, want false, false", g, ok)
	}
}

// TestObjectGuestReuse frees one kind of goroutine's objects and has the
// other allocate in their place: guest reports the goroutine that
// allocated what the slot holds now.
func TestObjectGuestReuse(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1)) // one mcache, so slots come back
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	for _, a := range guestAllocs {
		if a.name == "noscan8" {
			continue // a host's goes to a tiny block, which a guest never reuses
		}
		n := 2048
		if strings.HasPrefix(a.name, "large") {
			n = 16
		}
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/from-guest=%v", a.name, first), func(t *testing.T) {
				guestSink = make([]unsafe.Pointer, n)
				onGoroutine(first, func() {
					for i := range guestSink {
						guestSink[i] = a.alloc()
					}
				})
				// Free every other object, recording the bytes it occupied
				// (a large object's pages may come back at another offset),
				// and keep the rest. A span left partly used goes back to
				// the allocator's partial list, which it refills from before
				// taking a new span, so the freed slots come back; a span
				// freed whole returns its pages to the heap, and whether the
				// next span reuses them is the page allocator's affair.
				freed := make(map[uintptr]bool, n)
				var kept []unsafe.Pointer
				for i, p := range guestSink {
					checkGuest(t, "first", p, a.size, first)
					if i%2 == 0 {
						freed[uintptr(p)] = true
						freed[uintptr(p)+a.size-1] = true
					} else {
						kept = append(kept, p)
					}
				}
				clear(guestSink)
				runtime.GC() // frees half, and sweeps

				// Allocate at least n, and on until one lands in a freed
				// slot: a large object's pages go to the lowest free run
				// that fits, which may be one this test did not free.
				reused := 0
				guestSink = guestSink[:0]
				onGoroutine(!first, func() {
					for len(guestSink) < n || reused == 0 && len(guestSink) < 8*n {
						p := a.alloc()
						guestSink = append(guestSink, p)
						if freed[uintptr(p)] || freed[uintptr(p)+a.size-1] {
							reused++
						}
					}
				})
				for _, p := range guestSink {
					checkGuest(t, "second", p, a.size, !first)
				}
				clear(guestSink)
				runtime.GC()
				// The objects that survived both collections keep their bit.
				for _, p := range kept {
					checkGuest(t, "kept", p, a.size, first)
				}
				if reused == 0 {
					t.Fatalf("none of %d allocations reused a freed slot; the test shows nothing", n)
				}
				t.Logf("%d of %d allocations reused a slot", reused, len(guestSink))
			})
		}
	}
}

// TestObjectGuestConcurrent allocates on guest and host goroutines at once
// while collections run, and checks each object, at its allocation and
// while it stays live, through a number of collections.
func TestObjectGuestConcurrent(t *testing.T) {
	const cycles = 20
	var stop atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan string, 1)
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			guest := w%2 == 0
			goplus.SetNoTinyAlloc(guest)
			var ring [64]unsafe.Pointer
			for i := 0; !stop.Load(); i++ {
				a := guestAllocs[i%len(guestAllocs)]
				if strings.HasPrefix(a.name, "large") && i%16 != 0 {
					continue
				}
				ring[i%len(ring)] = a.alloc()
				for _, p := range [...]unsafe.Pointer{ring[i%len(ring)], ring[(i*7+3)%len(ring)]} {
					if p == nil {
						continue
					}
					if _, _, _, g, ok := goplus.ObjectGuest(p); !ok || g != guest {
						select {
						case errs <- fmt.Sprintf("%s on guest=%v goroutine: ObjectGuest = guest %v, ok %v", a.name, guest, g, ok):
						default:
						}
						return
					}
				}
			}
		}()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	start := ms.NumGC
	for ms.NumGC-start < cycles && len(errs) == 0 {
		runtime.GC()
		runtime.ReadMemStats(&ms)
	}
	stop.Store(true)
	wg.Wait()
	select {
	case e := <-errs:
		t.Fatal(e)
	default:
	}
}

// fillJunk allocates n byte slices of size bytes and fills them with a
// non-zero pattern. It frees every other one, returning their addresses,
// and returns the rest, which the caller keeps alive so that the spans
// stay partly used and their freed slots come back (see
// TestObjectGuestReuse).
func fillJunk(n, size int) (freed map[uintptr]bool, kept [][]byte) {
	freed = make(map[uintptr]bool, n)
	junk := make([][]byte, n)
	for i := range junk {
		junk[i] = make([]byte, size)
		for j := range junk[i] {
			junk[i][j] = 0xa5
		}
		if i%2 == 0 {
			freed[uintptr(unsafe.Pointer(unsafe.SliceData(junk[i])))] = true
		} else {
			kept = append(kept, junk[i])
		}
	}
	clear(junk)
	runtime.GC()
	return freed, kept
}

// TestGuestZeroing has a host fill slots with a pattern and free them, then
// allocates in their place with functions that ask the allocator not to
// zero, and counts the slots in which the pattern survives past the
// value's length. A host's allocations find it (which shows the slots
// were reused with their bytes); a guest's never do.
func TestGuestZeroing(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	str := strings.Repeat("x", 1<<16)
	var sinkString string
	makers := []struct {
		name   string
		n      int // the value's length
		slot   int // the slot it gets
		count  int
		make   func(n int) unsafe.Pointer
		values bool // the value's own bytes are left unwritten too
	}{
		{"MakeNoZero/specialised", 33, 48, 2048, makeNoZero, true},
		{"MakeNoZero/generic", 150, 160, 2048, makeNoZero, true},
		{"MakeNoZero/large", 40000, 40960, 16, makeNoZero, true}, // MakeNoZero asks for whole pages
		{"concat/specialised", 70, 80, 2048, func(n int) unsafe.Pointer {
			sinkString = str[:n/2] + str[:n-n/2]
			return unsafe.Pointer(unsafe.StringData(sinkString))
		}, false},
		{"concat/generic", 150, 160, 2048, func(n int) unsafe.Pointer {
			sinkString = str[:n/2] + str[:n-n/2]
			return unsafe.Pointer(unsafe.StringData(sinkString))
		}, false},
		{"bytes.ToUpper", 70, 80, 2048, func(n int) unsafe.Pointer {
			return unsafe.Pointer(unsafe.SliceData(bytes.ToUpper([]byte(str[:n]))))
		}, false},
	}
	for _, m := range makers {
		t.Run(m.name, func(t *testing.T) {
			for _, guest := range []bool{false, true} {
				junk, kept := fillJunk(m.count, m.slot)
				// Allocate at least count, and on until one reuses a junk
				// slot (see TestObjectGuestReuse).
				var reused, stale int
				guestSink = guestSink[:0]
				onGoroutine(guest, func() {
					for len(guestSink) < m.count || reused == 0 && len(guestSink) < 8*m.count {
						p := m.make(m.n)
						guestSink = append(guestSink, p)
						if junk[uintptr(p)] {
							reused++
						}
					}
				})
				for _, p := range guestSink {
					base, size, ok := goplus.ObjectExtent(p)
					if !ok || base != p || size != uintptr(m.slot) {
						t.Fatalf("guest=%v: ObjectExtent(%p) = (%p, %d, %v), want (%p, %d, true)",
							guest, p, base, size, ok, p, m.slot)
					}
					from := m.n
					if m.values {
						from = 0
					}
					for _, c := range unsafe.Slice((*byte)(p), size)[from:] {
						if c != 0 {
							stale++
							break
						}
					}
				}
				clear(guestSink)
				runtime.KeepAlive(kept)
				kept = nil
				runtime.GC() // so that the next round's junk takes these slots
				t.Logf("guest=%v: %d of %d reused a junk slot, %d kept junk", guest, reused, len(guestSink), stale)
				if reused == 0 {
					t.Fatalf("guest=%v: no allocation reused a junk slot; the test shows nothing", guest)
				}
				if !guest && stale == 0 {
					t.Fatalf("host: no slot kept its junk; the test shows nothing")
				}
				if guest && stale != 0 {
					t.Errorf("guest: %d of %d slots kept junk a freed object left", stale, len(guestSink))
				}
			}
		})
	}
}

func makeNoZero(n int) unsafe.Pointer {
	return unsafe.Pointer(unsafe.SliceData(bytealg.MakeNoZero(n)))
}

// The cost of a guest's zeroing and recording, against the same work on a
// host goroutine.

func BenchmarkGuestToUpper(b *testing.B) {
	s := []byte(strings.Repeat("hello, world ", 8)) // 104 bytes
	for _, guest := range []bool{false, true} {
		b.Run(fmt.Sprintf("guest=%v", guest), func(b *testing.B) {
			defer goplus.SetNoTinyAlloc(goplus.SetNoTinyAlloc(guest))
			for b.Loop() {
				guestSink = append(guestSink[:0], unsafe.Pointer(unsafe.SliceData(bytes.ToUpper(s))))
			}
		})
	}
}

func BenchmarkGuestConcat(b *testing.B) {
	for _, n := range []int{10, 70, 300} {
		x := strings.Repeat("y", n/2)
		for _, guest := range []bool{false, true} {
			b.Run(fmt.Sprintf("len=%d/guest=%v", n, guest), func(b *testing.B) {
				defer goplus.SetNoTinyAlloc(goplus.SetNoTinyAlloc(guest))
				var s string
				for b.Loop() {
					s = x + x
					guestSink = append(guestSink[:0], unsafe.Pointer(unsafe.StringData(s)))
				}
			})
		}
	}
}
