// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package runtime_test

import (
	"goplus"
	"iter"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"testing"
)

// The tests here have a goroutine come under a stack limit while its stack
// is already bigger than the limit allows (trendvidia/go#123). The limit
// must hold from its next call: the stack is shrunk back to the limit, and
// a recursion is refused within it. Before, the first growth inside Run
// came at the big stack's end, and where that stack's doubling was past
// the process-wide maximum, the process ended with a fatal "stack
// overflow".

// bindMaxStack is the process-wide maximum for these tests: big enough
// that a limit which does not hold fails the test rather than the process.
const bindMaxStack = 64 << 20

// runBound runs f inside d.Run on a new goroutine, and returns what
// escaped Run. Unlike runRestore, it leaves the process-wide maximum as
// the test set it.
func runBound(d *goplus.AllocDomain, f func()) (escaped any) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { escaped = recover() }()
		d.Run(f)
	}()
	<-done
	return escaped
}

// bindRefusal runs restoreDeep, which must be refused, and returns how
// many bytes of stack it reached.
func bindRefusal(t *testing.T) (used int) {
	t.Helper()
	func() {
		defer func() {
			if p := recover(); !isMaxStack(p) {
				panic(p)
			}
		}()
		restoreDeep(0)
	}()
	return restoreDepth << 10
}

// checkBound fails t unless the stack, entered at size before, was past
// limit, and after is within it, as is the recursion that reached about
// used bytes. A level of restoreDeep is about 1 KiB, a little less or more
// by platform, hence the slack.
func checkBound(t *testing.T, limit, before, after uintptr, used int) {
	t.Helper()
	if before <= limit {
		t.Fatalf("the stack was %d bytes before it came under the limit, within the %d-byte limit: the test does not test a stack past it", before, limit)
	}
	if after > limit {
		t.Errorf("the stack came under the limit at %d bytes and was still %d bytes at the next call, past the %d-byte limit", before, after, limit)
	}
	if uintptr(used) > limit+limit/16 {
		t.Errorf("the stack came under the limit at %d bytes, and the recursion was refused at about %d bytes, past the %d-byte limit", before, used, limit)
	}
}

// TestGoplusMaxStackBindGrown enters Run on a stack the goroutine grew
// before, outside Run.
func TestGoplusMaxStackBindGrown(t *testing.T) {
	needMaxStack(t)
	// A collection could shrink the stack grown outside Run.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer debug.SetMaxStack(debug.SetMaxStack(bindMaxStack))
	d := goplus.NewAllocDomain()
	d.SetMaxStack(restoreLimit)
	var before, after uintptr
	var used int
	done := make(chan struct{})
	go func() {
		defer close(done)
		restorePad(3000, restoreSmall) // grows the stack to 4 MiB
		before = runtime.GoplusStackSize()
		d.Run(func() {
			restoreSmall()
			after = runtime.GoplusStackSize()
			used = bindRefusal(t)
		})
	}()
	<-done
	checkBound(t, restoreLimit, before, after, used)
}

// bindPark calls f about n KiB deeper than its caller, as restorePad does,
// without writing a variable other goroutines doing the same write.
//
//go:noinline
func bindPark(n int, f func()) int {
	var buf [1<<10 - 64]byte
	v := restoreTouch(buf[:], n)
	if n == 0 {
		f()
		return v
	}
	return v + bindPark(n-1, f) + restoreTouch(buf[:], n+1)
}

// TestGoplusMaxStackBindStartingSize starts goroutines on a stack bigger
// than the limit, as the runtime does after a collection that saw deep
// stacks (gcComputeStartingStackSize): this is how trendvidia/go#123 was
// seen in CI, after TestMaxStackPrintln's recursion to 64 MiB. A new
// goroutine that calls Run, and the body of an iter.Pull iterator started
// inside Run, must each be held to the limit.
func TestGoplusMaxStackBindStartingSize(t *testing.T) {
	needMaxStack(t)
	defer debug.SetMaxStack(debug.SetMaxStack(bindMaxStack))
	gcPercent := debug.SetGCPercent(-1)
	defer func() {
		debug.SetGCPercent(gcPercent)
		// The next collection that sees only ordinary stacks starts new
		// goroutines small again; the first one still sees this test's.
		runtime.GC()
		runtime.GC()
	}()

	// A collection while goroutines are deep in a recursion raises the
	// size new goroutines start with.
	ready, release := make(chan struct{}), make(chan struct{})
	var parked sync.WaitGroup
	for range 4 {
		parked.Go(func() {
			bindPark(16<<10, func() {
				ready <- struct{}{}
				<-release
			})
		})
		<-ready
	}
	runtime.GC()
	close(release)
	parked.Wait()

	// How large depends on how many goroutines the collection saw, all of
	// this binary's: the limit is a quarter of it.
	start := []metrics.Sample{{Name: "/gc/stack/starting-size:bytes"}}
	metrics.Read(start)
	limit := uintptr(start[0].Value.Uint64() / 4)
	if limit < 64<<10 {
		t.Fatalf("after a collection that saw stacks of 16 MiB, goroutines start on %d bytes of stack; the test needs at least four times 64 KiB", 4*limit)
	}
	d := goplus.NewAllocDomain()
	d.SetMaxStack(uint64(limit))

	// A goroutine the runtime reuses starts on that size; a new one starts
	// on the smallest stack. The goroutines that exited above are reused.
	var before, after uintptr
	var used int
	for range 10 {
		done := make(chan struct{})
		go func() {
			defer close(done)
			before = runtime.GoplusStackSize()
			if before <= limit {
				return
			}
			d.Run(func() {
				restoreSmall()
				after = runtime.GoplusStackSize()
				used = bindRefusal(t)
			})
		}()
		<-done
		if before > limit {
			break
		}
	}
	checkBound(t, limit, before, after, used)

	// An iterator body is a goroutine too, which starts on the same size.
	// A probe body, in a domain without a limit, records it; the runtime
	// reuses the probe's goroutine, the last to exit on this P, for the
	// body created right after it. A probe on a new goroutine starts on
	// the smallest stack, and the next on its goroutine, reused, does not.
	var bodyBefore, bodyAfter uintptr
	var bodyUsed int
	escaped := runBound(d, func() {
		goplus.NewAllocDomain().Run(func() {
			for range 10 {
				probe, stopProbe := iter.Pull(func(yield func(int) bool) {
					bodyBefore = runtime.GoplusStackSize()
				})
				probe()
				stopProbe()
				if bodyBefore > limit {
					break
				}
			}
		})
		next, stop := iter.Pull(func(yield func(int) bool) {
			restoreSmall()
			bodyAfter = runtime.GoplusStackSize()
			restoreDeep(0)
		})
		defer stop()
		defer func() { bodyUsed = restoreDepth << 10 }()
		next()
	})
	if !isMaxStack(escaped) {
		t.Fatalf("the iterator body's recursion inside Run escaped Run with %v, want goplus.ErrMaxStack", escaped)
	}
	checkBound(t, limit, bodyBefore, bodyAfter, bodyUsed)
}

// TestGoplusMaxStackBindNested returns to a Run call from a Run call on a
// domain without a limit, in which the stack grew past the outer limit.
func TestGoplusMaxStackBindNested(t *testing.T) {
	needMaxStack(t)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer debug.SetMaxStack(debug.SetMaxStack(bindMaxStack))
	outer := goplus.NewAllocDomain()
	outer.SetMaxStack(restoreLimit)
	inner := goplus.NewAllocDomain()
	var before, after uintptr
	var used int
	done := make(chan struct{})
	go func() {
		defer close(done)
		outer.Run(func() {
			inner.Run(func() {
				restorePad(3000, restoreSmall)
				before = runtime.GoplusStackSize()
			})
			restoreSmall()
			after = runtime.GoplusStackSize()
			used = bindRefusal(t)
		})
	}()
	<-done
	checkBound(t, restoreLimit, before, after, used)
}

// TestGoplusMaxStackBindNestedRefusal has a Run call with a bigger limit
// refuse a growth, and its panic leave for an enclosing Run call with a
// smaller limit, where it is recovered: the stack must be shrunk to the
// smaller limit, not to the bigger one that refused.
func TestGoplusMaxStackBindNestedRefusal(t *testing.T) {
	needMaxStack(t)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer debug.SetMaxStack(debug.SetMaxStack(bindMaxStack))
	outer := goplus.NewAllocDomain()
	outer.SetMaxStack(restoreLimit)
	inner := goplus.NewAllocDomain()
	inner.SetMaxStack(8 << 20)
	var innerUsed int
	var after uintptr
	var used int
	done := make(chan struct{})
	go func() {
		defer close(done)
		outer.Run(func() {
			func() {
				defer func() {
					if p := recover(); !isMaxStack(p) {
						panic(p)
					}
					innerUsed = restoreDepth << 10
				}()
				inner.Run(func() { restoreDeep(0) })
			}()
			restoreSmall()
			after = runtime.GoplusStackSize()
			used = bindRefusal(t)
		})
	}()
	<-done
	if innerUsed <= restoreLimit {
		t.Fatalf("the inner Run refused at about %d bytes, within the outer %d-byte limit: the test does not test a stack past it", innerUsed, restoreLimit)
	}
	checkBound(t, restoreLimit, uintptr(innerUsed), after, used)
}

// TestGoplusMaxStackBindPullResumed has an iter.Pull body, created inside
// Run, grow its stack while resumed from outside Run, then be resumed from
// inside Run again.
func TestGoplusMaxStackBindPullResumed(t *testing.T) {
	needMaxStack(t)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer debug.SetMaxStack(debug.SetMaxStack(bindMaxStack))
	d := goplus.NewAllocDomain()
	d.SetMaxStack(restoreLimit)
	var before, after uintptr
	var used int
	var escaped any
	done := make(chan struct{})
	go func() {
		defer close(done)
		var next func() (int, bool)
		var stop func()
		// The body stays in the domain it was created in.
		d.Run(func() {
			next, stop = iter.Pull(func(yield func(int) bool) {
				restorePad(3000, restoreSmall)
				before = runtime.GoplusStackSize()
				yield(0)
				restoreSmall()
				after = runtime.GoplusStackSize()
				restoreDeep(0)
			})
		})
		defer stop()
		next() // outside Run: the body's growths are not refused
		defer func() { escaped = recover() }()
		d.Run(func() {
			defer func() { used = restoreDepth << 10 }()
			next()
		})
	}()
	<-done
	if !isMaxStack(escaped) {
		t.Fatalf("the iterator body's recursion inside Run escaped Run with %v, want goplus.ErrMaxStack", escaped)
	}
	checkBound(t, restoreLimit, before, after, used)
}

// hookedBindHelper stands for runtime code that compiled code calls, as
// hookedRestoreHelper does, and that then calls f, as deferreturn calls a
// deferred function: f runs while the refusal of the helper's growth waits
// for the helper to return.
//
//go:noinline
func hookedBindHelper(f func()) {
	hookedRestoreLeaf(0)
	f()
}

// TestGoplusMaxStackBindLatePending enters and leaves a Run call while a
// refusal raised late is pending: the restore must wait for the refusal's
// recovery, as it does when no Run call comes between. Done when the Run
// call came, the restore would shrink the stack before the refusal's panic
// ran, leaving its deferred call too little stack, and would be spent, so
// the stack stayed past the limit after the recovery.
func TestGoplusMaxStackBindLatePending(t *testing.T) {
	needMaxStack(t)
	runtime.SetGoplusTestRuntimeFunc(hookedPrefix)
	defer runtime.SetGoplusTestRuntimeFunc("")
	inner := goplus.NewAllocDomain()
	inner.SetMaxStack(restoreLimit)
	before := runtime.GoplusLateRefusals()
	recoverRefusalsOf(t, func() {
		hookedBindHelper(func() { inner.Run(restoreSmall) })
	}, func() {}, func() {})
	if late := runtime.GoplusLateRefusals() - before; late < 5 {
		t.Fatalf("%d of the 5 refusals waited for a runtime call; the test does not test late refusals", late)
	}
}
