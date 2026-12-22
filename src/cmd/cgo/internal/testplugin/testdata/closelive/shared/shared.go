// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package shared is linked into both the host and the plugin, and
// starts a goroutine the first time it is used, as many packages do.
package shared

import "sync"

var (
	mu      sync.Mutex
	started bool
	work    = make(chan chan int)
)

// Ask starts the goroutine if it is not running, and has it answer.
func Ask() int {
	mu.Lock()
	if !started {
		started = true
		go loop()
	}
	mu.Unlock()
	c := make(chan int)
	work <- c
	return <-c
}

func loop() {
	for n := 1; ; n++ {
		c := <-work
		c <- n
	}
}
