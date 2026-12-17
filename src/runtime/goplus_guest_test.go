// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package runtime_test

import (
	"fmt"
	"internal/goexperiment"
	"internal/runtime/gc"
	"runtime"
	"testing"
	"unsafe"
)

// TestGoplusGuestBitsCoverSizeClasses checks that a span's goplus guest
// bits have one for every object of every size class.
func TestGoplusGuestBitsCoverSizeClasses(t *testing.T) {
	most := 0
	for c := 1; c < gc.NumSizeClasses; c++ {
		n := int(gc.SizeClassToNPages[c]) * gc.PageSize / int(gc.SizeClassToSize[c])
		most = max(most, n)
		if n > runtime.GoplusGuestBitsBytes*8 {
			t.Errorf("size class %d (%d bytes, %d pages) has %d objects to a span; guest bits hold %d",
				c, gc.SizeClassToSize[c], gc.SizeClassToNPages[c], n, runtime.GoplusGuestBitsBytes*8)
		}
	}
	t.Logf("at most %d objects to a span; guest bits hold %d", most, runtime.GoplusGuestBitsBytes*8)
}

var goplusGuestSink [][]byte

// TestGoplusGuestBitsFreed checks that a span's guest bits go with the
// span: a guest that allocates and drops large objects, a span each,
// does not keep a set of bits per object it ever allocated.
func TestGoplusGuestBitsFreed(t *testing.T) {
	const n = 1000
	runtime.GC()
	before := runtime.GoplusGuestBitsInUse()
	done := make(chan uintptr)
	go func() {
		runtime.SetGoplusGuest(true)
		for range n {
			goplusGuestSink = append(goplusGuestSink, make([]byte, 64<<10))
		}
		done <- runtime.GoplusGuestBitsInUse()
	}()
	during := <-done
	goplusGuestSink = nil
	runtime.GC()
	after := runtime.GoplusGuestBitsInUse()
	t.Logf("spans with guest bits: %d before, %d with %d large guest objects live, %d after they are freed", before, during, n, after)
	if during < before+n {
		t.Fatalf("%d large guest objects live, but only %d spans gained guest bits", n, during-before)
	}
	if after > before+n/10 {
		t.Errorf("%d spans with guest bits after the guest's objects were freed, %d before", after, before)
	}
}

// TestGoplusGuestFreegc checks that an object freed with freegc, outside
// sweep, loses its guest bit before the slot is reused.
func TestGoplusGuestFreegc(t *testing.T) {
	if !goexperiment.RuntimeFreegc {
		t.Skip("needs GOEXPERIMENT=runtimefreegc")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1)) // the reused object stays on this P
	done := make(chan error)
	go func() {
		defer runtime.SetGoplusGuest(runtime.SetGoplusGuest(true))
		reused := 0
		for range 100 {
			runtime.SetGoplusGuest(true)
			p := unsafe.Pointer(unsafe.SliceData(make([]byte, 48)))
			goplusGuestSink = append(goplusGuestSink[:0], unsafe.Slice((*byte)(p), 48))
			if !runtime.GoplusIsGuest(p) {
				done <- fmt.Errorf("guest allocation %p is not the guest's", p)
				return
			}
			goplusGuestSink = goplusGuestSink[:0]
			runtime.Freegc(p, 48, true)

			runtime.SetGoplusGuest(false)
			q := unsafe.Pointer(unsafe.SliceData(make([]byte, 48)))
			goplusGuestSink = append(goplusGuestSink[:0], unsafe.Slice((*byte)(q), 48))
			if q != p {
				continue
			}
			reused++
			if runtime.GoplusIsGuest(q) {
				done <- fmt.Errorf("host allocation %p, in the slot a guest freed with freegc, is the guest's", q)
				return
			}
		}
		if reused == 0 {
			done <- fmt.Errorf("no host allocation reused the slot freegc freed; the test shows nothing")
			return
		}
		t.Logf("%d of 100 host allocations reused the slot freegc freed", reused)
		done <- nil
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
