// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus

import "unsafe"

// ObjectExtent reports the heap object containing p: the address the
// allocator returned for it, and the size of the slot it occupies.
//
// ok is false when p does not point into an object in the Go heap: a
// pointer into a goroutine stack, a global variable, memory allocated
// outside Go (C, mmap), or nil. The caller treats those as extent
// unknown.
//
// The size is the allocator's slot, not the size that was requested. It
// is the requested size rounded up to the object's size class, or to a
// whole number of pages for a large object, so it may include padding
// past the end of the value. Small pointer-free objects may also be
// packed several to a slot by the tiny allocator; for those the extent
// covers the whole 16-byte block, neighbours included. A caller that
// needs the exact bounds of a value, rather than of its allocation,
// combines the extent with the value's type.
//
// ObjectExtent is safe to call concurrently with garbage collection. As
// long as the caller holds p, the object stays allocated and the result
// stays valid.
func ObjectExtent(p unsafe.Pointer) (base unsafe.Pointer, size uintptr, ok bool) {
	// The runtime takes p as an integer: a pointer argument to a function
	// without a body would be assumed to escape, moving every value it is
	// asked about to the heap. p stays live across the call because it is
	// used below, and the runtime half is nosplit, so a stack cannot move
	// under it.
	b, n := runtime_objectExtent(uintptr(p))
	if b == 0 {
		return nil, 0, false
	}
	// base is derived from p, which points into the same allocation.
	return unsafe.Add(p, -(uintptr(p) - b)), n, true
}

// ObjectPointerFree reports the heap object containing p, as
// [ObjectExtent] does, and whether that object holds no pointer words.
//
// noPointers is true when the object was allocated with a type that has
// no pointers, or with no type at all (the bytes of a string, say). The
// garbage collector then never looks for pointers anywhere in its slot,
// padding included, and no word of the slot is one; for a tiny
// allocation that holds for the whole 16-byte block, since only
// pointer-free objects share one. noPointers is false when the object's
// type has pointers, even if the word in question is not one of them,
// and whenever ok is false.
//
// It is as safe to call concurrently with garbage collection as
// [ObjectExtent], and its results stay valid for as long as the caller
// holds p.
func ObjectPointerFree(p unsafe.Pointer) (base unsafe.Pointer, size uintptr, noPointers, ok bool) {
	// See ObjectExtent for why p is passed as an integer.
	b, n, noscan := runtime_objectPointerFree(uintptr(p))
	if b == 0 {
		return nil, 0, false, false
	}
	return unsafe.Add(p, -(uintptr(p) - b)), n, noscan, true
}

// Implemented in runtime.

//go:linkname runtime_objectExtent
func runtime_objectExtent(p uintptr) (base, size uintptr)

//go:linkname runtime_objectPointerFree
func runtime_objectPointerFree(p uintptr) (base, size uintptr, noscan bool)
