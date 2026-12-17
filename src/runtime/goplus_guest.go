// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Which heap objects a goplus guest allocated (trendvidia/go#128).
//
// A goroutine with goplus.SetNoTinyAlloc on (g.goplusNoTiny) is a guest's:
// govm runs its guests on such goroutines. Every allocation it makes is
// zeroed in full, whatever needzero the caller passed, and is recorded as
// the guest's in a bit per object, kept beside the span:
//
//   - The allocator sets the bit, after the allocation, in goplusMarkGuest:
//     from mallocgc's generic path, and from postMallocgc in the
//     size-specialised functions, which send a guest's allocations to
//     their slow path.
//   - Sweep clears the bit of every object it frees, so a free slot never
//     has one, and an allocation by any other goroutine needs no work.
//     freegc, which frees without sweep, clears it too.
//   - The bits are allocated on the span's first guest allocation and
//     freed with the span.
//
// Host goroutines pay a test of g.goplusNoTiny on each allocation, and
// sweep a nil test per span.

package runtime

import (
	"internal/runtime/atomic"
	"internal/runtime/sys"
	"unsafe"
)

// goplusGuestBits has a bit per object of a heap span. No size class has
// more than 1024 objects to a span (8-byte objects in one page); a large
// object span has one. TestGoplusGuestBitsCoverSizeClasses checks the bound.
type goplusGuestBits struct {
	_ sys.NotInHeap
	b [goplusGuestBitsBytes]uint8
}

const goplusGuestBitsBytes = 1024 / 8

// goplusMarkGuest records that x, an object the calling goroutine has
// just allocated, is a guest's.
//
// The span may have left the allocating P's mcache since, and be being
// swept, so the bit is set atomically: sweep clears bits atomically
// too, and x, being live, is marked and keeps its own.
func goplusMarkGuest(x unsafe.Pointer) {
	s := spanOfHeap(uintptr(x))
	if s == nil {
		throw("goplusMarkGuest: not a heap object")
	}
	idx := s.objIndex(uintptr(x))
	bits := (*goplusGuestBits)(atomic.Loadp(unsafe.Pointer(&s.goplusGuest)))
	if bits == nil {
		systemstack(func() {
			bits = mheap_.goplusGuestBitsOf(s)
		})
	}
	atomic.Or8(&bits.b[idx/8], 1<<(idx%8))
}

// goplusGuestBitsOf returns s's guest bits, allocating them if s has none.
//
//go:systemstack
func (h *mheap) goplusGuestBitsOf(s *mspan) *goplusGuestBits {
	lock(&h.lock)
	bits := s.goplusGuest
	if bits == nil {
		bits = (*goplusGuestBits)(h.goplusGuestAlloc.alloc()) // zeroed
		atomic.StorepNoWB(unsafe.Pointer(&s.goplusGuest), unsafe.Pointer(bits))
	}
	unlock(&h.lock)
	return bits
}

// goplusClearGuest clears the guest bit of the object at x, which is
// being freed outside sweep (freegc).
func goplusClearGuest(x uintptr) {
	s := spanOfHeap(x)
	if s == nil {
		return
	}
	if bits := (*goplusGuestBits)(atomic.Loadp(unsafe.Pointer(&s.goplusGuest))); bits != nil {
		idx := s.objIndex(x)
		atomic.And8(&bits.b[idx/8], ^uint8(1<<(idx%8)))
	}
}

// goplusIsGuest reports whether object idx of s is a guest's.
//
//go:nosplit
func goplusIsGuest(s *mspan, idx uintptr) bool {
	bits := (*goplusGuestBits)(atomic.Loadp(unsafe.Pointer(&s.goplusGuest)))
	return bits != nil && atomic.Load8(&bits.b[idx/8])&(1<<(idx%8)) != 0
}
