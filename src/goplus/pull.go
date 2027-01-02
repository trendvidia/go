// Copyright 2027 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus

import (
	"internal/race"
	"iter"
	"unsafe"
)

type coro struct{}

//go:linknamestd newcoro runtime.newcoro
func newcoro(func(*coro)) *coro

//go:linknamestd coroswitch runtime.coroswitch
func coroswitch(*coro)

//go:linknamestd goplusCoroRecovers runtime.goplusCoroRecovers
func goplusCoroRecovers(*coro)

// Pull is [iter.Pull], except that when seq ends by calling
// [runtime.Goexit], next and stop report it to their caller and return.
// The next and stop of iter.Pull call runtime.Goexit themselves then,
// which ends the goroutine that called them.
//
// The Goexit is a real one on the coroutine seq runs on: it runs the
// deferred calls of seq and of the functions seq called, in which recover
// returns nil, and no other code of theirs. It is complete, and the
// coroutine has ended, when next or stop returns.
//
// goexit is true in the result of the one call, to next or to stop,
// during which seq called Goexit. That call to next returns the zero V
// and a false ok. The sequence is over, so later calls to next return the
// zero V, false and false, and later calls to stop return false.
//
// A panic is reported as iter.Pull reports it: if seq panics during a
// call to next or stop, that call panics with the same value. That
// includes a panic by a call that Goexit deferred, unless another
// recovers it. A panic in seq that a deferred call to Goexit cuts short
// is reported as a Goexit.
//
// In every other way next and stop are those of iter.Pull: stop must be
// called unless next has returned a false ok or panicked, neither may be
// called from two goroutines at once, and an [AllocDomain] treats seq as
// it does the body of an iter.Pull iterator.
//
// Also as with iter.Pull, seq must hold no [runtime.LockOSThread] of its
// own when it ends or yields: the process would end with a fatal error,
// whether seq returns or calls Goexit.
func Pull[V any](seq iter.Seq[V]) (next func() (v V, ok, goexit bool), stop func() (goexit bool)) {
	// This is iter.Pull with the report of a Goexit in place of the
	// Goexit, and is to be kept in step with it. It is a copy so that
	// iter.Pull stays as it is, and so that no panic is needed to carry the
	// report past iter.Pull's own call to runtime.Goexit.
	var pull struct {
		v          V
		ok         bool
		done       bool
		yieldNext  bool
		seqDone    bool // to detect Goexit
		goexit     bool // seq called Goexit
		racer      int
		panicValue any
	}
	// The coroutine is made last, as in iter.Pull: nothing that the stack
	// limit or the allocation budget could refuse may come between newcoro
	// and the return, or the coroutine would stay parked forever.
	var c *coro
	next = func() (v1 V, ok1, goexit bool) {
		race.Write(unsafe.Pointer(&pull.racer)) // detect races

		if pull.done {
			return
		}
		if pull.yieldNext {
			panic("goplus.Pull: next called again before yield")
		}
		pull.yieldNext = true
		race.Release(unsafe.Pointer(&pull.racer))
		coroswitch(c)
		race.Acquire(unsafe.Pointer(&pull.racer))

		if pull.panicValue != nil {
			panic(pull.panicValue)
		}
		if pull.goexit {
			// pull.v is still the last value seq yielded.
			return v1, false, true
		}
		return pull.v, pull.ok, false
	}
	stop = func() (goexit bool) {
		race.Write(unsafe.Pointer(&pull.racer)) // detect races

		if pull.done {
			return false
		}
		pull.done = true
		race.Release(unsafe.Pointer(&pull.racer))
		coroswitch(c)
		race.Acquire(unsafe.Pointer(&pull.racer))

		if pull.panicValue != nil {
			panic(pull.panicValue)
		}
		return pull.goexit
	}
	c = newcoro(func(c *coro) {
		race.Acquire(unsafe.Pointer(&pull.racer))
		if pull.done {
			race.Release(unsafe.Pointer(&pull.racer))
			return
		}
		yield := func(v1 V) bool {
			if pull.done {
				return false
			}
			if !pull.yieldNext {
				panic("goplus.Pull: yield called again before next")
			}
			pull.yieldNext = false
			pull.v, pull.ok = v1, true
			race.Release(unsafe.Pointer(&pull.racer))
			coroswitch(c)
			race.Acquire(unsafe.Pointer(&pull.racer))
			return !pull.done
		}
		// Recover and propagate panics from seq, and note a Goexit.
		defer func() {
			goplusCoroRecovers(nil)
			if p := recover(); p != nil {
				pull.panicValue = p
			} else if !pull.seqDone {
				pull.goexit = true
			}
			pull.done = true // Invalidate iterator
			race.Release(unsafe.Pointer(&pull.racer))
		}()
		// Only from here on does a panic reach the caller of next or
		// stop, so only from here may a domain refuse the body.
		goplusCoroRecovers(c)
		seq(yield)
		var v0 V
		pull.v, pull.ok = v0, false
		pull.seqDone = true
	})
	return next, stop
}
