// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus_test

import (
	"bytes"
	"fmt"
	"goplus"
	"internal/race"
	"internal/testenv"
	"math"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
	"weak"
)

// A copyCase is a layout the copy and clear tests run on: pointer-free
// ones with byte and word alignment, and ones with pointer words that
// are small, record their type with the object (headerMin), have a
// pointer past the first word of the mask, or are large objects.
type copyCase struct {
	name        string
	size, align uintptr
	ptrs        []uintptr // pointer words, ascending
}

var copyCases = []copyCase{
	{"1B", 1, 1, nil},
	{"12B", 12, 4, nil},
	{"4w-noptr", 4 * ptrSize, ptrSize, nil},
	{"4w", 4 * ptrSize, ptrSize, []uintptr{1, 3}},
	{"128w", 128 * ptrSize, ptrSize, []uintptr{1, 70}},
	{"8192w", 8192 * ptrSize, ptrSize, []uintptr{1, 1000}},
}

func ptrMask(ptrs []uintptr) []byte {
	if len(ptrs) == 0 {
		return nil
	}
	mask := make([]byte, ptrs[len(ptrs)-1]/8+1)
	for _, w := range ptrs {
		mask[w/8] |= 1 << (w % 8)
	}
	return mask
}

func (c copyCase) layout() *goplus.Layout { return goplus.NewLayout(c.size, c.align, ptrMask(c.ptrs)) }

// fill gives the n values at p a pattern from seed in their scalar bytes
// and a fresh node in each pointer word.
func (c copyCase) fill(p unsafe.Pointer, n int, seed byte) {
	for e := range n {
		v := unsafe.Add(p, uintptr(e)*c.size)
		b := unsafe.Slice((*byte)(v), c.size)
		for i := range b {
			b[i] = seed + byte(e*31+i*7)
		}
		for _, w := range c.ptrs {
			*(*unsafe.Pointer)(unsafe.Add(v, w*ptrSize)) = newNode(uint64(seed)<<32 | uint64(e)<<16 | uint64(w))
		}
	}
}

// checkNodes fails if a pointer word of the n values at p holds a node
// that was freed and its memory reused.
func (c copyCase) checkNodes(t *testing.T, p unsafe.Pointer, n int) {
	t.Helper()
	for e := range n {
		for _, w := range c.ptrs {
			q := *(*unsafe.Pointer)(unsafe.Add(p, uintptr(e)*c.size+w*ptrSize))
			if q == nil {
				continue
			}
			if nd := (*wbNode)(q); nd.check != ^nd.id {
				t.Fatalf("value %d, word %d: holds a freed and reused node", e, w)
			}
		}
	}
}

// gcLoop runs collections back to back until the returned stop is
// called, so that what the test does meanwhile overlaps marking.
func gcLoop() (stop func(), cycles *atomic.Int64) {
	cycles = new(atomic.Int64)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				runtime.GC()
				cycles.Add(1)
			}
		}
	})
	return func() { close(done); wg.Wait() }, cycles
}

// nodeJunk allocates garbage the size of a node, so that a node freed
// too early is soon overwritten.
func nodeJunk() {
	var junk [][4]uint64
	for range 10 {
		runtime.GC()
		for range 4000 {
			junk = append(junk, [4]uint64{0xdead, 0xbeef, 0xdead, 0xbeef})
		}
		junk = junk[len(junk)/2:]
	}
	runtime.KeepAlive(junk)
}

// TestLayoutCopyClear checks what Copy, CopyArray, Clear and ClearArray
// write against Go's copy and clear on a byte model of the same memory,
// overlapping runs in both directions included, while collections run;
// then that every node the values still hold survived them.
func TestLayoutCopyClear(t *testing.T) {
	stop, cycles := gcLoop()
	defer stop()
	for _, c := range copyCases {
		t.Run(c.name, func(t *testing.T) {
			const n = 8
			l := c.layout()
			size := l.Size()
			at := func(p unsafe.Pointer, i int) unsafe.Pointer { return unsafe.Add(p, uintptr(i)*size) }
			mem := func(p unsafe.Pointer) []byte { return unsafe.Slice((*byte)(p), n*size) }
			a, b := l.NewArray(n), l.NewArray(n)
			c.fill(a, n, 1)
			c.fill(b, n, 2)
			ma, mb := slices.Clone(mem(a)), slices.Clone(mem(b))
			el := func(m []byte, i, k int) []byte { return m[uintptr(i)*size : uintptr(i+k)*size] }
			check := func(what string) {
				t.Helper()
				if !bytes.Equal(mem(a), ma) {
					t.Fatalf("%s: memory differs from Go's copy and clear on the same bytes", what)
				}
			}

			l.Copy(at(a, 2), at(a, 5))
			copy(el(ma, 2, 1), el(ma, 5, 1))
			check("Copy")
			l.Copy(at(a, 3), at(a, 3))
			check("Copy onto itself")
			l.Copy(at(a, 7), at(b, 0))
			copy(el(ma, 7, 1), el(mb, 0, 1))
			check("Copy between objects")

			l.CopyArray(at(a, 1), at(a, 0), 5)
			copy(el(ma, 1, 5), el(ma, 0, 5))
			check("CopyArray overlapping forward")
			l.CopyArray(at(a, 0), at(a, 2), 6)
			copy(el(ma, 0, 6), el(ma, 2, 6))
			check("CopyArray overlapping backward")
			l.CopyArray(at(a, 4), at(b, 1), 3)
			copy(el(ma, 4, 3), el(mb, 1, 3))
			check("CopyArray between objects")
			l.CopyArray(at(a, 2), at(a, 2), 4)
			check("CopyArray onto itself")
			l.CopyArray(a, b, 0)
			check("CopyArray of 0 values")

			l.Clear(at(a, 6))
			clear(el(ma, 6, 1))
			check("Clear")
			l.ClearArray(at(a, 1), 3)
			clear(el(ma, 1, 3))
			check("ClearArray")
			l.ClearArray(a, 0)
			check("ClearArray of 0 values")

			nodeJunk()
			c.checkNodes(t, a, n)
			runtime.KeepAlive(b)
		})
	}
	t.Logf("%d collections", cycles.Load())
}

// val4 is a Go type of the "4w" case's shape: words 1 and 3 are pointers.
type val4 struct {
	s0 uintptr
	p1 unsafe.Pointer
	s2 uintptr
	p3 unsafe.Pointer
}

// TestLayoutCopyClearStack copies to and from a Go variable on the stack
// of a struct type with the layout's shape, and clears it.
func TestLayoutCopyClearStack(t *testing.T) {
	l := copyCases[3].layout()
	if l.Size() != unsafe.Sizeof(val4{}) {
		t.Fatalf("layout size %d, val4 size %d", l.Size(), unsafe.Sizeof(val4{}))
	}
	h := l.New()
	copyCases[3].fill(h, 1, 3)
	var v [2]val4
	l.Copy(unsafe.Pointer(&v[0]), h)
	if *(*val4)(h) != v[0] {
		t.Fatal("Copy to the stack did not copy the value")
	}
	l.CopyArray(unsafe.Pointer(&v[1]), unsafe.Pointer(&v[0]), 1)
	l.Clear(h)
	if *(*val4)(h) != (val4{}) {
		t.Fatal("Clear left the value nonzero")
	}
	l.Copy(h, unsafe.Pointer(&v[1]))
	if *(*val4)(h) != v[0] {
		t.Fatal("Copy from the stack did not copy the value")
	}
	l.ClearArray(unsafe.Pointer(&v[0]), 2)
	if v != [2]val4{} {
		t.Fatal("ClearArray on the stack left a value nonzero")
	}
	runtime.GC()
	copyCases[3].checkNodes(t, h, 1)
}

// TestLayoutCopyClearNoAlloc pins that the pointers the methods take do
// not escape: a caller's stack values stay on the stack.
func TestLayoutCopyClearNoAlloc(t *testing.T) {
	if race.Enabled {
		t.Skip("the race detector's instrumentation allocates")
	}
	l := copyCases[3].layout()
	allocs := testing.AllocsPerRun(100, func() {
		var a, b [4]val4
		a[0].s0 = 1
		l.Copy(unsafe.Pointer(&b[0]), unsafe.Pointer(&a[0]))
		l.CopyArray(unsafe.Pointer(&b[1]), unsafe.Pointer(&a[1]), 3)
		l.Clear(unsafe.Pointer(&a[0]))
		l.ClearArray(unsafe.Pointer(&b[0]), 4)
	})
	if allocs != 0 {
		t.Fatalf("%v allocations per run: a stack value passed to a Layout method escaped", allocs)
	}
}

func TestLayoutCopyClearPanics(t *testing.T) {
	l := goplus.NewLayout(2*ptrSize, ptrSize, []byte{1})
	p := l.NewArray(2)
	cases := map[string]func(){
		"CopyArray(-1)":        func() { l.CopyArray(p, p, -1) },
		"ClearArray(-1)":       func() { l.ClearArray(p, -1) },
		"CopyArray(overflow)":  func() { l.CopyArray(p, p, math.MaxInt) },
		"ClearArray(overflow)": func() { l.ClearArray(p, math.MaxInt) },
	}
	if ptrSize == 8 {
		// A size that does not overflow but no allocation can have. A
		// 32-bit port can allocate up to the top of its address space.
		cases["CopyArray(above limit)"] = func() { l.CopyArray(p, p, math.MaxInt/int(2*ptrSize)) }
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			f()
		})
	}
}

// stressVal is the shape of the stress's layouts; stash and restore go
// through stack values of it.
type stressVal interface {
	val4 | val128
}

// val128 is a Go type of the "128w" case's shape: words 1 and 70 are
// pointers, the second past the first word of the pointer mask.
type val128 struct {
	_  uintptr
	p1 unsafe.Pointer
	_  [68]uintptr
	p2 unsafe.Pointer
	_  [57]uintptr
}

// TestLayoutCopyClearStress moves and clears pointers with the Layout
// methods only, while collections run back to back, then checks that no
// node still reachable was freed and reused. Each kind of call is made
// where its write barrier is what keeps a node alive:
//
//   - Copy and CopyArray swap values and runs between two heap arrays,
//     so each overwrites a pointer that may be a node's last reference
//     from the heap and installs one the collector may have passed;
//   - CopyArray shifts runs within an array, overlapping, both ways;
//   - Clear and ClearArray clear a value or a run after it was copied to
//     a stack variable, which takes no barrier: the stack may already be
//     scanned, so only the clear's record of what it overwrote keeps the
//     nodes alive. They are copied back from the stack at least one
//     collection later, and checked first.
//
// Nodes reached only through these values are checked for reuse;
// TestLayoutCopyClearCheckmark reruns it where the runtime checks every
// cycle's marking directly.
func TestLayoutCopyClearStress(t *testing.T) {
	t.Run("4w", func(t *testing.T) { layoutStress[val4](t, copyCases[3], 1024) })
	t.Run("128w", func(t *testing.T) { layoutStress[val128](t, copyCases[4], 128) })
}

func layoutStress[V stressVal](t *testing.T, c copyCase, slots int) {
	l := c.layout()
	if l.Size() != unsafe.Sizeof(*new(V)) {
		t.Fatalf("layout size %d, Go value size %d", l.Size(), unsafe.Sizeof(*new(V)))
	}
	size := l.Size()
	defer debug.SetGCPercent(debug.SetGCPercent(1))
	cycles := 60
	if testing.Short() {
		cycles = 20
	}
	workers := min(runtime.GOMAXPROCS(0), 4)

	const (
		opCopy = iota
		opCopyArray
		opShift
		opClear
		opClearArray
		opRestore
		nOps
	)
	opNames := [nOps]string{"Copy swap", "CopyArray swap", "CopyArray shift", "Clear", "ClearArray", "restore"}
	var gcs atomic.Int64
	stop := make(chan struct{})
	start := make(chan struct{})
	go func() {
		<-start
		for range cycles {
			runtime.GC()
			gcs.Add(1)
		}
		close(stop)
	}()

	counts := make([][nOps]int, workers)
	errs := make(chan string, workers)
	var ready, wg sync.WaitGroup
	ready.Add(workers)
	for w := range workers {
		wg.Go(func() {
			const maxRun = 8
			r := rand.New(rand.NewPCG(uint64(w), 2))
			a, b := l.NewArray(slots), l.NewArray(slots)
			c.fill(a, slots, byte(4*w))
			c.fill(b, slots, byte(4*w+1))
			tmp := l.NewArray(maxRun)
			at := func(p unsafe.Pointer, i int) unsafe.Pointer { return unsafe.Add(p, uintptr(i)*size) }
			// The stashes: stack values, and where and when each was taken.
			var one [4]V
			var run [2][maxRun]V
			type taken struct {
				slot, n int
				gc      int64
				full    bool
			}
			var oneAt [len(one)]taken
			var runAt [len(run)]taken
			bad := func(p unsafe.Pointer, n int) bool {
				for e := range n {
					for _, wd := range c.ptrs {
						q := *(*unsafe.Pointer)(unsafe.Add(p, uintptr(e)*size+wd*ptrSize))
						if q != nil {
							if nd := (*wbNode)(q); nd.check != ^nd.id {
								return true
							}
						}
					}
				}
				return false
			}
			var junk [][4]uint64
			next := uint64(w+1) << 48
			ready.Done()
			for n := 0; ; n++ {
				if n%64 == 0 {
					select {
					case <-stop:
						goto verify
					default:
					}
					// Fresh nodes into one value, and node-sized garbage.
					var v V
					vp := unsafe.Pointer(&v)
					for _, wd := range c.ptrs {
						*(*unsafe.Pointer)(unsafe.Add(vp, wd*ptrSize)) = newNode(next)
						next++
					}
					l.Copy(at(a, r.IntN(slots)), vp)
					junk = append(junk, [4]uint64{0xdead, 0xbeef, 0xdead, 0xbeef})
					if len(junk) > 256 {
						junk = nil
					}
				}
				k := 1 + r.IntN(maxRun)
				i, j := r.IntN(slots-maxRun), r.IntN(slots-maxRun)
				op := r.IntN(nOps)
				switch op {
				case opCopy:
					l.Copy(tmp, at(a, i))
					l.Copy(at(a, i), at(b, j))
					l.Copy(at(b, j), tmp)
				case opCopyArray:
					l.CopyArray(tmp, at(a, i), k)
					l.CopyArray(at(a, i), at(b, j), k)
					l.CopyArray(at(b, j), tmp, k)
				case opShift:
					if r.IntN(2) == 0 {
						l.CopyArray(at(b, i+1), at(b, i), k)
					} else {
						l.CopyArray(at(b, i), at(b, i+1), k)
					}
				case opClear:
					s := r.IntN(len(one))
					if oneAt[s].full {
						continue
					}
					l.Copy(unsafe.Pointer(&one[s]), at(a, i))
					l.Clear(at(a, i))
					oneAt[s] = taken{slot: i, n: 1, gc: gcs.Load(), full: true}
				case opClearArray:
					s := r.IntN(len(run))
					if runAt[s].full {
						continue
					}
					l.CopyArray(unsafe.Pointer(&run[s][0]), at(a, i), k)
					l.ClearArray(at(a, i), k)
					runAt[s] = taken{slot: i, n: k, gc: gcs.Load(), full: true}
				case opRestore:
					// Back from the stack, once a collection has started
					// and finished since the stash was taken.
					restored := 0
					for s := range one {
						if oneAt[s].full && gcs.Load() >= oneAt[s].gc+2 {
							if bad(unsafe.Pointer(&one[s]), 1) {
								errs <- "a value stashed on the stack after Clear holds a freed and reused node"
								return
							}
							l.Copy(at(a, oneAt[s].slot), unsafe.Pointer(&one[s]))
							one[s] = *new(V)
							oneAt[s].full = false
							restored++
						}
					}
					for s := range run {
						if runAt[s].full && gcs.Load() >= runAt[s].gc+2 {
							if bad(unsafe.Pointer(&run[s][0]), runAt[s].n) {
								errs <- "a run stashed on the stack after ClearArray holds a freed and reused node"
								return
							}
							l.CopyArray(at(a, runAt[s].slot), unsafe.Pointer(&run[s][0]), runAt[s].n)
							run[s] = [maxRun]V{}
							runAt[s].full = false
							restored++
						}
					}
					counts[w][op] += restored
					continue
				}
				counts[w][op]++
			}
		verify:
			for _, p := range []unsafe.Pointer{a, b} {
				if bad(p, slots) {
					errs <- "an array value holds a freed and reused node"
					return
				}
			}
			runtime.KeepAlive(junk)
		})
	}
	ready.Wait()
	close(start)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	// Positive markers: every kind of call was made across the run, the
	// stashes among them held across collections.
	var total [nOps]int
	for _, cs := range counts {
		for op, n := range cs {
			total[op] += n
		}
	}
	for op, n := range total {
		if n < cycles/2 {
			t.Errorf("%s made %d times across %d collections: too few to test its barrier", opNames[op], n, cycles)
		}
	}
	t.Logf("%d workers, %d collections; calls: %v %v", workers, cycles, opNames, total)
}

// TestLayoutCopyClearCheckmark reruns the stress with
// GODEBUG=gccheckmark=1, under which the runtime marks the heap again
// with the world stopped after each cycle and throws if the concurrent
// mark missed a reachable node: it finds a missing barrier directly,
// where the stress needs the node's memory to be reused.
func TestLayoutCopyClearCheckmark(t *testing.T) {
	if os.Getenv("GOPLUS_LAYOUT_CHILD") != "" {
		t.Skip("in child")
	}
	testenv.MustHaveExec(t)
	cmd := testenv.Command(t, testenv.Executable(t), "-test.run=^TestLayoutCopyClearStress$", "-test.v", "-test.short")
	cmd.Env = append(os.Environ(), "GODEBUG=gccheckmark=1", "GOPLUS_LAYOUT_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestLayoutCopyClearStress") {
		t.Fatalf("stress under gccheckmark=1 failed: %v\n%s", err, out)
	}
}

// TestLayoutCollectedAfterCopyClear is #141's last done-when: copying and
// clearing a layout's values does not keep its type alive; it is freed
// once its objects are gone, as one never copied is.
func TestLayoutCollectedAfterCopyClear(t *testing.T) {
	for _, size := range []uintptr{4 * ptrSize, 1024, 64 << 10} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			l := goplus.NewLayout(size, ptrSize, []byte{1})
			a := l.NewArray(4)
			*(*unsafe.Pointer)(a) = newNode(1)
			var v [64 << 10 / ptrSize]unsafe.Pointer // on the stack; its pointer word 0 matches
			at := func(i int) unsafe.Pointer { return unsafe.Add(a, uintptr(i)*size) }
			l.Copy(at(1), at(0))
			l.CopyArray(at(2), at(0), 2)
			l.Copy(unsafe.Pointer(&v), at(3))
			l.Clear(at(0))
			l.ClearArray(at(1), 3)
			l.Clear(unsafe.Pointer(&v))
			wt := weak.Make((*byte)(goplus.LayoutType(l)))
			l, a = nil, nil
			for i := 0; i < 10 && wt.Value() != nil; i++ {
				runtime.GC()
			}
			if wt.Value() != nil {
				t.Fatal("the type was not freed after its values were copied and cleared and its objects died")
			}
		})
	}
}

// TestLayoutCopyClearRace checks that the race detector sees each
// method's accesses: a child process makes the call while another
// goroutine writes the same memory, and must report the race.
func TestLayoutCopyClearRace(t *testing.T) {
	if op := os.Getenv("GOPLUS_LAYOUT_RACE"); op != "" {
		layoutRaceChild(op)
		return
	}
	if !race.Enabled {
		t.Skip("needs the race detector")
	}
	testenv.MustHaveExec(t)
	for _, op := range []string{"Copy-dst", "Copy-src", "CopyArray", "Clear", "ClearArray"} {
		t.Run(op, func(t *testing.T) {
			cmd := testenv.Command(t, testenv.Executable(t), "-test.run=^TestLayoutCopyClearRace$", "-test.v")
			cmd.Env = append(os.Environ(), "GOPLUS_LAYOUT_RACE="+op)
			out, _ := cmd.CombinedOutput()
			if !strings.Contains(string(out), "WARNING: DATA RACE") {
				t.Fatalf("no race reported between %s and a plain write:\n%s", op, out)
			}
		})
	}
}

func layoutRaceChild(op string) {
	l := copyCases[3].layout()
	a, b := l.NewArray(2), l.NewArray(2)
	done := make(chan struct{})
	target := a // the memory the call accesses and the plain write races with
	if op == "Copy-src" {
		target = b
	}
	go func() {
		switch op {
		case "Copy-dst", "Copy-src":
			l.Copy(a, b)
		case "CopyArray":
			l.CopyArray(a, b, 2)
		case "Clear":
			l.Clear(a)
		case "ClearArray":
			l.ClearArray(a, 2)
		}
		close(done)
	}()
	*(*uintptr)(unsafe.Add(target, 2*ptrSize)) = 1
	<-done
}

// BenchmarkLayoutCopyClear compares each method with the reflect form
// govm uses for the same operation today, on a 4-word value with two
// pointer words (and runs of 16 of them), with no collection running.
// The pointer-free rows compare with Go's copy and clear of the bytes.
//
// The ClearArray rows clear a different run each time, from 64 of them:
// on an Apple M3 Max, zeroing the same 512 bytes back to back costs two
// to four times as much and varies run to run, Go's own clear included,
// so a loop over one run measures that and not the call.
func BenchmarkLayoutCopyClear(b *testing.B) {
	const n = 16
	l := copyCases[3].layout()
	rt := reflect.TypeFor[val4]()
	st := reflect.SliceOf(rt)
	const runs = 64
	d, s := l.NewArray(n*runs), l.NewArray(n)
	copyCases[3].fill(s, n, 5)
	run := func(p unsafe.Pointer, i int) unsafe.Pointer { return unsafe.Add(p, uintptr(i%runs*n)*l.Size()) }
	slice := func(p unsafe.Pointer) reflect.Value {
		h := struct {
			p    unsafe.Pointer
			l, c int
		}{p, n, n}
		return reflect.NewAt(st, unsafe.Pointer(&h)).Elem()
	}
	runtime.GC()
	b.Run("Copy/goplus", func(b *testing.B) {
		for b.Loop() {
			l.Copy(d, s)
		}
	})
	b.Run("Copy/reflect.Value.Set", func(b *testing.B) {
		for b.Loop() {
			reflect.NewAt(rt, d).Elem().Set(reflect.NewAt(rt, s).Elem())
		}
	})
	b.Run("CopyArray16/goplus", func(b *testing.B) {
		for b.Loop() {
			l.CopyArray(d, s, n)
		}
	})
	b.Run("CopyArray16/reflect.Copy", func(b *testing.B) {
		for b.Loop() {
			reflect.Copy(slice(d), slice(s))
		}
	})
	b.Run("Clear/goplus", func(b *testing.B) {
		for b.Loop() {
			l.Clear(d)
		}
	})
	b.Run("Clear/reflect.Value.SetZero", func(b *testing.B) {
		for b.Loop() {
			reflect.NewAt(rt, d).Elem().SetZero()
		}
	})
	b.Run("ClearArray16/goplus", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			l.ClearArray(run(d, i), n)
		}
	})
	b.Run("ClearArray16/reflect.Value.Clear", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			slice(run(d, i)).Clear()
		}
	})

	np := copyCases[2].layout()
	nd, ns := np.NewArray(n*runs), np.NewArray(n)
	bytesOf := func(p unsafe.Pointer, k int) []byte { return unsafe.Slice((*byte)(p), uintptr(k)*np.Size()) }
	b.Run("NoPtr/Copy/goplus", func(b *testing.B) {
		for b.Loop() {
			np.Copy(nd, ns)
		}
	})
	b.Run("NoPtr/Copy/copy", func(b *testing.B) {
		for b.Loop() {
			copy(bytesOf(nd, 1), bytesOf(ns, 1))
		}
	})
	b.Run("NoPtr/CopyArray16/goplus", func(b *testing.B) {
		for b.Loop() {
			np.CopyArray(nd, ns, n)
		}
	})
	b.Run("NoPtr/CopyArray16/copy", func(b *testing.B) {
		for b.Loop() {
			copy(bytesOf(nd, n), bytesOf(ns, n))
		}
	})
	b.Run("NoPtr/Clear/goplus", func(b *testing.B) {
		for b.Loop() {
			np.Clear(nd)
		}
	})
	b.Run("NoPtr/Clear/clear", func(b *testing.B) {
		for b.Loop() {
			clear(bytesOf(nd, 1))
		}
	})
	b.Run("NoPtr/ClearArray16/goplus", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			np.ClearArray(run(nd, i), n)
		}
	})
	b.Run("NoPtr/ClearArray16/clear", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			clear(bytesOf(run(nd, i), n))
		}
	})
	runtime.KeepAlive(d)
	runtime.KeepAlive(s)
}
