// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus_test

import (
	"goplus"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"testing"
	"unsafe"
)

// fullSlice allocates a slice of at least n elements and returns it at its
// full capacity. append on a nil slice rounds the request up to the
// allocator's size (growslice calls roundupsize), so cap*sizeof(T) is the
// slot the allocator handed out, less any malloc header: an expected
// extent derived independently of ObjectExtent's own span arithmetic.
func fullSlice[T any](n int) []T {
	s := append([]T(nil), make([]T, n)...)
	return s[:cap(s)]
}

func checkExtent[T any](t *testing.T, s []T) {
	t.Helper()
	want := unsafe.Pointer(unsafe.SliceData(s))
	wantSize := uintptr(len(s)) * unsafe.Sizeof(s[0])
	for _, i := range []int{0, len(s) / 2, len(s) - 1} {
		p := unsafe.Pointer(&s[i])
		base, size, ok := goplus.ObjectExtent(p)
		if !ok || base != want || size != wantSize {
			t.Fatalf("%T len %d: ObjectExtent(&s[%d]) = (%p, %d, %v), want (%p, %d, true)",
				s, len(s), i, base, size, ok, want, wantSize)
		}
		// The last byte of the object is inside it too.
		last := unsafe.Add(want, wantSize-1)
		if base, size, ok := goplus.ObjectExtent(last); !ok || base != want || size != wantSize {
			t.Fatalf("%T len %d: ObjectExtent(last byte) = (%p, %d, %v), want (%p, %d, true)",
				s, len(s), base, size, ok, want, wantSize)
		}
		// ObjectPointerFree reports the same extent, and whether T has
		// pointers as its reflect description says.
		wantNoPtrs := !hasPointers(reflect.TypeFor[T]())
		for _, q := range []unsafe.Pointer{p, last} {
			base, size, noPtrs, ok := goplus.ObjectPointerFree(q)
			if !ok || base != want || size != wantSize || noPtrs != wantNoPtrs {
				t.Fatalf("%T len %d: ObjectPointerFree(%p) = (%p, %d, %v, %v), want (%p, %d, %v, true)",
					s, len(s), q, base, size, noPtrs, ok, want, wantSize, wantNoPtrs)
			}
		}
	}
}

// hasPointers reports whether a value of type t holds any pointer word,
// walking the type rather than asking the runtime: the oracle for
// ObjectPointerFree's noPointers.
func hasPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Map, reflect.Chan,
		reflect.Func, reflect.Interface, reflect.String, reflect.Slice:
		return true
	case reflect.Array:
		return t.Len() > 0 && hasPointers(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if hasPointers(t.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

// TestObjectExtentSizes covers every size class, with and without
// pointers (so with heap bits in the span, and with a malloc header), and
// large objects spanning several pages.
func TestObjectExtentSizes(t *testing.T) {
	var keep []any
	checked := 0
	// Pointer-free objects below 16 bytes go to the tiny allocator; they
	// are covered by TestObjectExtentTiny.
	for n := 16; n <= 40<<10; {
		b := fullSlice[byte](n)
		checkExtent(t, b)
		p := fullSlice[unsafe.Pointer]((n + 7) / 8)
		checkExtent(t, p)
		keep = append(keep, b, p)
		checked++
		// Step past the slot just checked, which lands in the next class.
		n = len(b) + 1
	}
	for _, n := range []int{64 << 10, 1<<20 + 3, 9 << 20} {
		checkExtent(t, fullSlice[byte](n))
		checkExtent(t, fullSlice[unsafe.Pointer](n/8))
		checked++
	}
	// A positive marker that the loop walked the size classes rather than
	// stopping early: there are more than 60 classes below 32 KiB.
	if checked < 60 {
		t.Fatalf("checked only %d sizes", checked)
	}
	runtime.KeepAlive(keep)
}

// TestObjectPointerFree covers types with and without pointers, each as
// a single small object, as an object with a malloc header (past 512
// bytes) and as a large one. ptrS is the shape govm#670 measured: an
// unsafe.Slice over N stays inside the slot and reaches P.
func TestObjectPointerFree(t *testing.T) {
	type ptrS struct {
		N int64
		P *int64
	}
	type noPtrS struct {
		N, M int64
	}
	type zeroPtrs struct {
		N int64
		_ [0]*int64 // no pointer words: the array is empty
	}
	type uintptrS struct {
		A, B uintptr
	}
	type strS struct {
		N int64
		S string
	}
	type tailPtr struct {
		N [100]int64
		P *int64 // the only pointer, after a long pointer-free prefix
	}
	type deep struct {
		A [3]noPtrS
		B [2]struct {
			N int64
			F func()
		}
	}
	cases := []struct {
		name       string
		wantNoPtrs bool
		run        func(t *testing.T, n int) bool
	}{
		{"ptrS", false, pointerFreeCase[ptrS]},
		{"noPtrS", true, pointerFreeCase[noPtrS]},
		{"zeroPtrs", true, pointerFreeCase[zeroPtrs]},
		{"uintptrS", true, pointerFreeCase[uintptrS]},
		{"strS", false, pointerFreeCase[strS]},
		{"any", false, pointerFreeCase[any]},
		{"tailPtr", false, pointerFreeCase[tailPtr]},
		{"deep", false, pointerFreeCase[deep]},
		{"float64", true, pointerFreeCase[float64]},
		{"chan", false, pointerFreeCase[chan int]},
		{"map", false, pointerFreeCase[map[int]int]},
	}
	ran := 0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, n := range []int{1, 100, 10000} {
				if noPtrs := c.run(t, n); noPtrs != c.wantNoPtrs {
					t.Fatalf("len %d: noPointers %v, want %v", n, noPtrs, c.wantNoPtrs)
				}
				ran++
			}
		})
	}
	// A positive marker that every case reached its check.
	if ran != 3*len(cases) {
		t.Fatalf("ran %d cases, want %d", ran, 3*len(cases))
	}
}

// pointerFreeCase allocates n values of T and checks that, for the first,
// middle and last of them, ObjectPointerFree reports the extent
// ObjectExtent does, one that contains the whole allocation, and the
// noPointers the reflect oracle gives for T. It returns that noPointers,
// for the caller to check against its own expectation.
//
// (checkExtent's exact size does not apply: cap*sizeof(T) is the slot
// only when sizeof(T) divides it.)
func pointerFreeCase[T any](t *testing.T, n int) bool {
	t.Helper()
	var s []T
	if n == 1 {
		s = unsafe.Slice(new(T), 1)
	} else {
		s = make([]T, n)
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(s)))
	end := start + uintptr(len(s))*unsafe.Sizeof(s[0])
	wantNoPtrs := !hasPointers(reflect.TypeFor[T]())
	for _, i := range []int{0, len(s) / 2, len(s) - 1} {
		q := unsafe.Pointer(&s[i])
		base, size, noPtrs, ok := goplus.ObjectPointerFree(q)
		eBase, eSize, eOK := goplus.ObjectExtent(q)
		if !ok || base != eBase || size != eSize || ok != eOK ||
			uintptr(base) > start || end > uintptr(base)+size || noPtrs != wantNoPtrs {
			t.Fatalf("%T len %d: ObjectPointerFree(&s[%d]) = (%p, %d, %v, %v), want ObjectExtent's (%p, %d, %v) containing [%#x, %#x), noPointers %v",
				s, n, i, base, size, noPtrs, ok, eBase, eSize, eOK, start, end, wantNoPtrs)
		}
	}
	runtime.KeepAlive(s)
	return wantNoPtrs
}

// TestObjectPointerFreeTiny checks a tiny allocation, whose block is
// shared with its neighbours: all of them are pointer-free.
func TestObjectPointerFreeTiny(t *testing.T) {
	x := new([3]byte)
	base, size, noPtrs, ok := goplus.ObjectPointerFree(unsafe.Pointer(&x[1]))
	if !ok || !noPtrs || size != 16 || uintptr(base) > uintptr(unsafe.Pointer(x)) {
		t.Fatalf("ObjectPointerFree(tiny) = (%p, %d, %v, %v), want a pointer-free 16-byte block containing %p",
			base, size, noPtrs, ok, x)
	}
	runtime.KeepAlive(x)
}

func TestObjectPointerFreeNotHeap(t *testing.T) {
	for _, p := range []unsafe.Pointer{nil, unsafe.Pointer(&global[10])} {
		if base, size, noPtrs, ok := goplus.ObjectPointerFree(p); ok || noPtrs || base != nil || size != 0 {
			t.Errorf("ObjectPointerFree(%p) = (%p, %d, %v, %v), want (nil, 0, false, false)", p, base, size, noPtrs, ok)
		}
	}
	if noPtrs, ok := stackPointerFree(); ok || noPtrs {
		t.Errorf("ObjectPointerFree(stack) = (%v, %v), want (false, false)", noPtrs, ok)
	}
	// As for stackExtent: the buffer must really be on the stack.
	if n := testing.AllocsPerRun(10, func() { stackPointerFree() }); n != 0 {
		t.Fatalf("stackPointerFree allocates %v times; its buffer escaped to the heap", n)
	}
}

//go:noinline
func stackPointerFree() (noPtrs, ok bool) {
	var buf [32]int64
	_, _, noPtrs, ok = goplus.ObjectPointerFree(unsafe.Pointer(&buf[3]))
	return noPtrs, ok
}

func TestObjectExtentStruct(t *testing.T) {
	type node struct {
		next *node
		val  [5]int64
		name string
	}
	x := new(node)
	base, size, ok := goplus.ObjectExtent(unsafe.Pointer(&x.name))
	if !ok || base != unsafe.Pointer(x) || size < unsafe.Sizeof(*x) {
		t.Fatalf("ObjectExtent(&x.name) = (%p, %d, %v), want (%p, >= %d, true)",
			base, size, ok, x, unsafe.Sizeof(*x))
	}
	runtime.KeepAlive(x)
}

// TestObjectExtentTiny documents that a tiny allocation's extent is the
// 16-byte block it shares with its neighbours.
func TestObjectExtentTiny(t *testing.T) {
	x := new([3]byte)
	base, size, ok := goplus.ObjectExtent(unsafe.Pointer(&x[1]))
	if !ok || size != 16 || uintptr(base) > uintptr(unsafe.Pointer(x)) ||
		uintptr(unsafe.Pointer(x))+3 > uintptr(base)+size {
		t.Fatalf("ObjectExtent(tiny) = (%p, %d, %v), want a 16-byte block containing %p", base, size, ok, x)
	}
	runtime.KeepAlive(x)
}

var global [64]byte

func TestObjectExtentNotHeap(t *testing.T) {
	if _, _, ok := goplus.ObjectExtent(nil); ok {
		t.Errorf("ObjectExtent(nil) ok")
	}
	if _, _, ok := goplus.ObjectExtent(unsafe.Pointer(&global[10])); ok {
		t.Errorf("ObjectExtent(global) ok")
	}
	if ok := stackExtent(); ok {
		t.Errorf("ObjectExtent(stack) ok")
	}
	// stackExtent's buffer must really be on the stack for the check above
	// to mean anything: if it escaped, it would allocate.
	if n := testing.AllocsPerRun(10, func() { stackExtent() }); n != 0 {
		t.Fatalf("stackExtent allocates %v times; its buffer escaped to the heap", n)
	}
}

//go:noinline
func stackExtent() bool {
	var buf [256]byte
	_, _, ok := goplus.ObjectExtent(unsafe.Pointer(&buf[100]))
	return ok
}

// TestObjectExtentConcurrentGC calls ObjectExtent on live objects while
// other goroutines churn the heap and collections run back to back.
func TestObjectExtentConcurrentGC(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(1))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var sink [][]unsafe.Pointer
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				sink = append(sink, make([]unsafe.Pointer, i%700))
				if len(sink) > 64 {
					sink = sink[:0]
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	iters := 20000
	if testing.Short() {
		iters = 2000
	}
	for i := range iters {
		s := fullSlice[unsafe.Pointer](1 + i%600)
		checkExtent(t, s)
	}
	close(stop)
	wg.Wait()
}

func BenchmarkObjectExtent(b *testing.B) {
	for _, n := range []int{64, 4 << 10, 1 << 20} {
		s := fullSlice[byte](n)
		p := unsafe.Pointer(&s[len(s)/2])
		b.Run(strconv.Itoa(n)+"B", func(b *testing.B) {
			for b.Loop() {
				goplus.ObjectExtent(p)
			}
		})
	}
}
