// Copyright 2027 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplus_test

import (
	"fmt"
	"goplus"
	"iter"
	"runtime"
	"slices"
	"sort"
	"testing"
)

// survives runs f on a goroutine of its own and fails t if f does not
// return: a Goexit that reached f's goroutine ends it with f unfinished.
func survives(t *testing.T, f func()) {
	t.Helper()
	returned := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
		returned = true
	}()
	<-done
	if !returned {
		t.Fatal("the goroutine that called next or stop was ended")
	}
}

// TestPullGoexit checks that a Goexit in the body of a Pull iterator runs
// the body's deferred calls with recover returning nil, ends the
// coroutine, and is reported to the caller of next or stop, which carries
// on (trendvidia/go#147).
func TestPullGoexit(t *testing.T) {
	// body yields 1 to n and then calls Goexit from inside a function that
	// recovers, as host code that calls a guest's callback may.
	var log []string
	body := func(n int) iter.Seq[int] {
		return func(yield func(int) bool) {
			defer func() { log = append(log, fmt.Sprint("outer ", recover())) }()
			for i := 1; i <= n; i++ {
				if !yield(i) {
					break
				}
			}
			func() {
				defer func() { log = append(log, fmt.Sprint("host ", recover())) }()
				s := []int{2, 1}
				sort.Slice(s, func(i, j int) bool {
					runtime.Goexit()
					return false
				})
				log = append(log, "after the call that called Goexit")
			}()
			log = append(log, "after the recovered call")
		}
	}
	wantLog := []string{"host <nil>", "outer <nil>"}

	for _, tc := range []struct {
		name  string
		yield int // values the body yields before its Goexit
		stop  int // values taken before stop; -1 to take all
	}{
		{"first next", 0, -1},
		{"later next", 3, -1},
		{"stop", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log = nil
			parked := parkedCoroutines()
			survives(t, func() {
				next, stop := goplus.Pull(body(tc.yield))
				take := tc.yield
				if tc.stop >= 0 {
					take = tc.stop
				}
				for i := 1; i <= take; i++ {
					if v, ok, goexit := next(); v != i || !ok || goexit {
						t.Errorf("next %d = %v, %v, %v; want %d, true, false", i, v, ok, goexit, i)
						return
					}
				}
				if log != nil {
					t.Errorf("the body logged %q before its Goexit", log)
					return
				}
				if tc.stop >= 0 {
					if !stop() {
						t.Error("stop did not report the Goexit")
					}
				} else if v, ok, goexit := next(); v != 0 || ok || !goexit {
					t.Errorf("next = %v, %v, %v; want 0, false, true", v, ok, goexit)
				}
				// The deferred calls were complete when the call returned.
				if !slices.Equal(log, wantLog) {
					t.Errorf("the body logged %q, want %q", log, wantLog)
				}
				if n := parkedCoroutines() - parked; n != 0 {
					t.Errorf("%d coroutines left parked after the Goexit", n)
				}
				// The Goexit is reported once.
				for range 2 {
					if v, ok, goexit := next(); v != 0 || ok || goexit {
						t.Errorf("next after the Goexit = %v, %v, %v; want 0, false, false", v, ok, goexit)
					}
					if stop() {
						t.Error("stop after the Goexit reported it again")
					}
				}
			})
		})
	}
}

// TestPullGoexitPanic checks which of a Goexit and a panic is reported
// when the body makes both.
func TestPullGoexitPanic(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       func()
		wantPanic  any
		wantGoexit bool
	}{
		{"Goexit cuts a panic short", func() {
			defer runtime.Goexit()
			panic("lost")
		}, nil, true},
		{"deferred call panics", func() {
			defer func() { panic("p") }()
			runtime.Goexit()
		}, "p", false},
		{"deferred call's panic is recovered", func() {
			defer func() { recover() }()
			defer func() { panic("p") }()
			runtime.Goexit()
		}, nil, true},
		{"recovered panic, then return", func() {
			defer func() { recover() }()
			panic("p")
		}, nil, false},
	} {
		for _, by := range []string{"next", "stop"} {
			t.Run(tc.name+"/"+by, func(t *testing.T) {
				survives(t, func() {
					next, stop := goplus.Pull(func(yield func(int) bool) {
						if by == "stop" {
							yield(1)
						}
						tc.body()
					})
					if by == "stop" {
						next()
					}
					var goexit bool
					p := func() (p any) {
						defer func() { p = recover() }()
						if by == "stop" {
							goexit = stop()
						} else {
							_, _, goexit = next()
						}
						return nil
					}()
					if p != tc.wantPanic || goexit != tc.wantGoexit {
						t.Errorf("panic %v, goexit %v; want %v, %v", p, goexit, tc.wantPanic, tc.wantGoexit)
					}
					if v, ok, goexit := next(); v != 0 || ok || goexit {
						t.Errorf("next after the end = %v, %v, %v; want 0, false, false", v, ok, goexit)
					}
				})
			})
		}
	}
}

// TestPullGoexitNested checks that a Goexit in an iter.Pull iterator
// that a Pull body runs goes on to the body, and is reported to the body's
// caller, and that the converse, a Pull in an iter.Pull, stops it.
func TestPullGoexitNested(t *testing.T) {
	quit := func(yield func(int) bool) { runtime.Goexit() }

	survives(t, func() {
		after := false
		next, stop := goplus.Pull(func(yield func(int) bool) {
			inner, stopInner := iter.Pull(quit)
			defer stopInner()
			inner()
			after = true
		})
		defer stop()
		if v, ok, goexit := next(); v != 0 || ok || !goexit {
			t.Errorf("next = %v, %v, %v; want 0, false, true", v, ok, goexit)
		}
		if after {
			t.Error("the body ran on after iter.Pull's next called Goexit in it")
		}
	})

	survives(t, func() {
		next, stop := iter.Pull(func(yield func(int) bool) {
			inner, stopInner := goplus.Pull(quit)
			defer stopInner()
			if _, _, goexit := inner(); goexit {
				yield(1)
			}
		})
		defer stop()
		if v, ok := next(); v != 1 || !ok {
			t.Errorf("next = %v, %v; want 1, true", v, ok)
		}
	})
}

// TestPullAsIter runs iterators that do not call Goexit through iter.Pull
// and through Pull, which must do the same with them.
func TestPullAsIter(t *testing.T) {
	type pullFunc func(iter.Seq[int]) (func() (int, bool), func())
	pulls := map[string]pullFunc{
		"iter.Pull": iter.Pull[int],
		"goplus.Pull": func(seq iter.Seq[int]) (func() (int, bool), func()) {
			next, stop := goplus.Pull(seq)
			return func() (int, bool) {
					v, ok, goexit := next()
					if goexit {
						t.Error("next reported a Goexit")
					}
					return v, ok
				}, func() {
					if stop() {
						t.Error("stop reported a Goexit")
					}
				}
		},
	}
	count := func(yield func(int) bool) {
		for i := 1; i <= 3 && yield(i); i++ {
		}
	}
	for _, tc := range []struct {
		name string
		seq  iter.Seq[int]
		ops  string // n: next, s: stop
		want string
	}{
		{"all", count, "nnnnns", "[1 true][2 true][3 true][0 false][0 false][stop]"},
		{"stop early", count, "nssn", "[1 true][stop][stop][0 false]"},
		{"stop first", count, "sn", "[stop][0 false]"},
		{"panic in next", func(yield func(int) bool) { yield(1); panic("p") }, "nnns", "[1 true][panic p][0 false][stop]"},
		{"panic in stop", func(yield func(int) bool) { yield(1); panic("p") }, "nsns", "[1 true][panic p][0 false][stop]"},
		{"yield after false", func(yield func(int) bool) {
			if !yield(1) && yield(2) {
				panic("yield returned true after stop")
			}
		}, "ns", "[1 true][stop]"},
	} {
		for name, pull := range pulls {
			next, stop := pull(tc.seq)
			got := ""
			for _, op := range tc.ops {
				func() {
					defer func() {
						if p := recover(); p != nil {
							got += fmt.Sprintf("[panic %v]", p)
						}
					}()
					if op == 's' {
						stop()
						got += "[stop]"
						return
					}
					v, ok := next()
					got += fmt.Sprintf("[%v %v]", v, ok)
				}()
			}
			if got != tc.want {
				t.Errorf("%s: %s: %s, want %s", tc.name, name, got, tc.want)
			}
		}
	}
}

// TestPullMisuse checks that a body that calls next is told so: next
// would otherwise switch the coroutine to itself.
func TestPullMisuse(t *testing.T) {
	var next func() (int, bool, bool)
	next, stop := goplus.Pull(func(yield func(int) bool) { next() })
	defer stop()
	defer func() {
		if p, want := recover(), "goplus.Pull: next called again before yield"; p != want {
			t.Errorf("next in the body panicked with %v, want %q", p, want)
		}
	}()
	next()
	t.Error("next in the body did not panic")
}

// BenchmarkPull measures one call to next, a round trip to the body.
func BenchmarkPull(b *testing.B) {
	forever := func(yield func(int) bool) {
		for yield(1) {
		}
	}
	b.Run("iter", func(b *testing.B) {
		next, stop := iter.Pull(forever)
		defer stop()
		for b.Loop() {
			next()
		}
	})
	b.Run("goplus", func(b *testing.B) {
		next, stop := goplus.Pull(forever)
		defer stop()
		for b.Loop() {
			next()
		}
	})
}
