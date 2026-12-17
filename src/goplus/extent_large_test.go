// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus_test

import (
	"fmt"
	"goplus"
	"internal/testenv"
	"os"
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

// largeSizes are byte counts above the largest size class, some a whole
// number of pages and some not. make, unlike append, does not round them
// up, so the object is exactly that long.
var largeSizes = []int{32<<10 + 1, 40000, 40960, 100 << 10, 1<<20 + 3, 9<<20 + 5}

// checkLargeExtent checks the extent of the large object at p, n bytes
// long: it is exactly the object, by each of the three functions, at its
// first and last byte, and the byte after it is outside every object.
func checkLargeExtent(t *testing.T, what string, p unsafe.Pointer, n uintptr) {
	t.Helper()
	for _, q := range []unsafe.Pointer{p, unsafe.Add(p, n-1)} {
		if b, s, ok := goplus.ObjectExtent(q); !ok || b != p || s != n {
			t.Errorf("%s: ObjectExtent(%p) = (%p, %d, %v), want (%p, %d, true)", what, q, b, s, ok, p, n)
		}
		if b, s, _, ok := goplus.ObjectPointerFree(q); !ok || b != p || s != n {
			t.Errorf("%s: ObjectPointerFree(%p) = (%p, %d, %v), want (%p, %d, true)", what, q, b, s, ok, p, n)
		}
		if b, s, _, _, ok := goplus.ObjectGuest(q); !ok || b != p || s != n {
			t.Errorf("%s: ObjectGuest(%p) = (%p, %d, %v), want (%p, %d, true)", what, q, b, s, ok, p, n)
		}
	}
	// The byte after the object, which a page-rounded extent covered
	// unless n is a whole number of pages. It must not be reported as part
	// of this object; whatever is there, if anything, is another one.
	past := uintptr(p) + n
	if b, _, ok := runtimeObjectExtent(past); ok && b == uintptr(p) {
		t.Errorf("%s: the byte after the object is reported as part of it", what)
	}
}

// runtimeObjectExtent asks about an address without making it a pointer,
// which, past the end of a large object, the garbage collector would
// reject if it found one on the stack.
//
//go:nosplit
func runtimeObjectExtent(p uintptr) (base uintptr, size uintptr, ok bool) {
	b, s, ok := goplus.ObjectExtent(unsafe.Pointer(p))
	return uintptr(b), s, ok
}

func TestObjectExtentLarge(t *testing.T) {
	for _, n := range largeSizes {
		b := make([]byte, n)
		checkLargeExtent(t, fmt.Sprintf("[]byte len %d", n), unsafe.Pointer(unsafe.SliceData(b)), uintptr(n))
		runtime.KeepAlive(b)
		np := (n + int(ptrSize) - 1) / int(ptrSize)
		ps := make([]unsafe.Pointer, np)
		checkLargeExtent(t, fmt.Sprintf("[]unsafe.Pointer len %d", np), unsafe.Pointer(unsafe.SliceData(ps)), uintptr(np)*ptrSize)
		runtime.KeepAlive(ps)
		var g unsafe.Pointer
		onGoroutine(true, func() { g = unsafe.Pointer(unsafe.SliceData(make([]byte, n))) })
		checkLargeExtent(t, fmt.Sprintf("guest []byte len %d", n), g, uintptr(n))
		if _, _, _, guest, _ := goplus.ObjectGuest(g); !guest {
			t.Errorf("guest []byte len %d: not reported as the guest's", n)
		}
		runtime.KeepAlive(g)
	}
}

// extentEnds holds a pointer to the last byte of every extent the child
// of TestObjectExtentGCAccepts was given, where the garbage collector
// finds them.
var extentEnds []unsafe.Pointer

// TestObjectExtentGCAccepts holds a pointer to the last byte of the extent
// of objects of every size class and of large objects, and collects. Each
// is a pointer the extent allows, so the garbage collector must accept it.
// Before trendvidia/go#129 a large object's extent ran to the end of its
// last page, and the collector stopped the program at such a pointer
// ("found bad pointer in Go heap"), so the check runs in a child process.
func TestObjectExtentGCAccepts(t *testing.T) {
	if os.Getenv("GOPLUS_EXTENT_CHILD") == "1" {
		extentGCChild()
		return
	}
	testenv.MustHaveExec(t)
	cmd := testenv.Command(t, testenv.Executable(t), "-test.run=^TestObjectExtentGCAccepts$", "-test.v")
	cmd.Env = append(os.Environ(), "GOPLUS_EXTENT_CHILD=1", "GODEBUG=invalidptr=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "extent ends survived") {
		t.Fatalf("child: %v\n%s", err, out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "extent ends survived") {
			t.Log(strings.TrimSpace(l))
		}
	}
}

func extentGCChild() {
	var keep []any
	add := func(p unsafe.Pointer) {
		base, size, ok := goplus.ObjectExtent(p)
		if !ok {
			panic(fmt.Sprintf("ObjectExtent(%p) not ok", p))
		}
		extentEnds = append(extentEnds, unsafe.Add(base, size-1))
	}
	for n := 16; n <= 32<<10; {
		b := fullSlice[byte](n)
		add(unsafe.Pointer(unsafe.SliceData(b)))
		keep = append(keep, b)
		n = len(b) + 1
	}
	for _, n := range largeSizes {
		b := make([]byte, n)
		ps := make([]unsafe.Pointer, n/int(ptrSize)+1)
		add(unsafe.Pointer(unsafe.SliceData(b)))
		add(unsafe.Pointer(unsafe.SliceData(ps)))
		keep = append(keep, b, ps)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.NumGC < before.NumGC+2 {
		panic("no collections ran")
	}
	runtime.KeepAlive(keep)
	fmt.Printf("extent ends survived: %d pointers held through %d collections\n", len(extentEnds), after.NumGC-before.NumGC)
}
