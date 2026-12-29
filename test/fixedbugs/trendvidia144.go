// run

// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// A bounds panic whose index is a folded constant outside 0..31 and
// whose bound is in a register printed a register number in place of
// the index on arm64, ppc64, riscv64 and s390x (trendvidia/go#144,
// golang/go#83150). issue83150.go covers a slice index and a 2-index
// slice; this covers strings, the cap bound of a 3-index slice, and the
// shape #144 was reported with: a constant held in a local variable.

package main

import "strings"

var (
	s   = make([]int, 8)
	str = "abc"
)

func sub(i, c int) int { return i - c } // inlined: i-c folds to a constant

//go:noinline
func strIndex() byte { return str[40] }

//go:noinline
func strIndexNeg() byte { return str[sub(-1, 2)] }

//go:noinline
func strSlice() string { return str[:40] }

//go:noinline
func sliceIndexNeg() int { return s[sub(0, 1)] }

//go:noinline
func slice3Cap() []int { return s[0:2:40] }

//go:noinline
func slice3CapNeg() []int { return s[0:2:sub(0, 3)] }

func check(f func(), want string) {
	defer func() {
		r := recover()
		if r == nil {
			panic("no panic (bug), want " + want)
		}
		got := r.(error).Error()
		if !strings.Contains(got, want) {
			panic("got " + got + ", want " + want)
		}
	}()
	f()
}

func main() {
	check(func() { strIndex() }, "index out of range [40] with length 3")
	check(func() { strIndexNeg() }, "index out of range [-3]")
	check(func() { strSlice() }, "slice bounds out of range [:40] with length 3")
	check(func() { sliceIndexNeg() }, "index out of range [-1]")
	check(func() { slice3Cap() }, "slice bounds out of range [::40] with capacity 8")
	check(func() { slice3CapNeg() }, "slice bounds out of range [::-3]")

	// The report's own shape: the index is a local variable that SSA
	// folds to a constant.
	local := []int{1, 2, 3}
	check(func() { k := 40; _ = local[k] }, "index out of range [40] with length 3")
	check(func() { k := 40; _ = str[k] }, "index out of range [40] with length 3")
	check(func() { k := 40; _ = local[:1:k] }, "slice bounds out of range [::40] with capacity 3")
}
