// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus

import "unsafe"

// A Layout describes heap objects by their size, alignment and which of
// their words hold pointers, and nothing else: no fields, names or
// methods. It is for a virtual machine that keeps guest values in
// ordinary Go memory and needs a Go type for each guest layout.
//
// Unlike a type made by reflect.StructOf, a Layout is not cached and is
// collected: once nothing refers to it and no object allocated from it
// is live, its memory is reclaimed. An object keeps its layout's type
// alive for as long as the object lives, so a Layout may be dropped
// while objects allocated from it remain in use.
//
// A Layout is safe for concurrent use.
type Layout struct {
	typ  unsafe.Pointer // the runtime's type; see runtime.goplus_newLayoutType
	size uintptr
}

// NewLayout returns a layout for objects of size bytes, aligned to
// align, whose pointer words are given by ptrmask: bit i%8 of
// ptrmask[i/8] set means that word i (the pointer-sized word at offset
// i*unsafe.Sizeof(uintptr(0))) holds a pointer the collector must trace.
// Bits past the end of the object are ignored, and a short ptrmask
// leaves the remaining words without pointers.
//
// size must be positive, a multiple of align, and no larger than the
// largest object the runtime can allocate. align must be a power of two
// no larger than the pointer size, and must equal it if any word holds a
// pointer. NewLayout panics otherwise.
//
// A word marked as a pointer must only ever hold nil or a valid pointer,
// as a Go pointer field must; the other words may hold anything. A store
// of a pointer into a pointer word must be recorded while the collector
// is marking, as Go code storing through a typed pointer does; generated
// code does so as [WriteBarrierFlag] describes, and [Layout.Copy],
// [Layout.CopyArray], [Layout.Clear] and [Layout.ClearArray] do so for
// whole values.
func NewLayout(size, align uintptr, ptrmask []byte) *Layout {
	const ptrSize = unsafe.Sizeof(uintptr(0))
	if size == 0 {
		panic("goplus: NewLayout with size 0")
	}
	if align == 0 || align > ptrSize || align&(align-1) != 0 {
		panic("goplus: NewLayout alignment must be a power of two no larger than the pointer size")
	}
	if size%align != 0 {
		panic("goplus: NewLayout size is not a multiple of its alignment")
	}
	// ptrWords ends at the last pointer word.
	words := size / ptrSize
	ptrWords := uintptr(0)
	for i := uintptr(0); i < words && i/8 < uintptr(len(ptrmask)); i++ {
		if ptrmask[i/8]&(1<<(i%8)) != 0 {
			ptrWords = i + 1
		}
	}
	if ptrWords != 0 && align != ptrSize {
		panic("goplus: NewLayout with pointer words must be pointer-aligned")
	}
	typ := runtime_newLayoutType(size, align, ptrWords, ptrmask)
	if typ == nil {
		panic("goplus: NewLayout size out of range")
	}
	return &Layout{typ: typ, size: size}
}

// Size reports the size in bytes of one object of the layout.
func (l *Layout) Size() uintptr { return l.size }

// New allocates a zeroed object of the layout and returns a pointer to it.
func (l *Layout) New() unsafe.Pointer { return runtime_layoutNew(l.typ) }

// NewArray allocates n contiguous zeroed objects of the layout, l.Size()
// bytes apart, and returns a pointer to the first. It panics if n is
// negative or the total size overflows.
func (l *Layout) NewArray(n int) unsafe.Pointer { return runtime_layoutNewArray(l.typ, n) }

// Copy copies the value of the layout at src to dst, as an assignment of
// a Go value of the same shape does: while the collector is marking, it
// records the pointers it overwrites and the ones it stores.
//
// dst and src must each point to a value of the layout: to an object New
// or NewArray allocated, or to memory whose words, from that address on,
// hold pointers exactly where the layout's do, such as a Go variable or
// field of a matching struct type. Either may be on a goroutine's stack
// or outside the Go heap. If the layout has pointer words, both must be
// pointer-aligned.
//
// Copy and the other methods below are seen by the race detector, msan
// and asan as the reads and writes they make.
func (l *Layout) Copy(dst, src unsafe.Pointer) { runtime_layoutCopy(l.typ, dst, src) }

// CopyArray copies n values of the layout, l.Size() bytes apart, from src
// to dst, as Go's copy does for slices: the two runs may overlap, and
// pointers are recorded as Copy records them. dst and src must each point
// to n values of the layout, as Copy describes. It panics if n is
// negative or the total size overflows.
func (l *Layout) CopyArray(dst, src unsafe.Pointer, n int) {
	runtime_layoutCopyArray(l.typ, dst, src, n)
}

// Clear zeroes the value of the layout at p, as an assignment of the zero
// value does: while the collector is marking, it records the pointers it
// overwrites. p must point to a value of the layout, as Copy describes.
func (l *Layout) Clear(p unsafe.Pointer) { runtime_layoutClear(l.typ, p) }

// ClearArray zeroes n values of the layout, l.Size() bytes apart, at p,
// as Go's clear does for a slice. p must point to n values of the layout,
// as Copy describes. It panics if n is negative or the total size
// overflows.
func (l *Layout) ClearArray(p unsafe.Pointer, n int) { runtime_layoutClearArray(l.typ, p, n) }

// Implemented in runtime.

//go:linkname runtime_newLayoutType
func runtime_newLayoutType(size, align, ptrWords uintptr, mask []byte) unsafe.Pointer

//go:linkname runtime_layoutNew
func runtime_layoutNew(t unsafe.Pointer) unsafe.Pointer

//go:linkname runtime_layoutNewArray
func runtime_layoutNewArray(t unsafe.Pointer, n int) unsafe.Pointer

// The copy and clear stubs keep dst, src and p from escaping, as
// reflect's do: without it a caller's stack values would move to the
// heap. The runtime keeps none of them.

//go:linkname runtime_layoutCopy
//go:noescape
func runtime_layoutCopy(t, dst, src unsafe.Pointer)

//go:linkname runtime_layoutCopyArray
//go:noescape
func runtime_layoutCopyArray(t, dst, src unsafe.Pointer, n int)

//go:linkname runtime_layoutClear
//go:noescape
func runtime_layoutClear(t, p unsafe.Pointer)

//go:linkname runtime_layoutClearArray
//go:noescape
func runtime_layoutClearArray(t, p unsafe.Pointer, n int)
