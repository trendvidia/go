// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import "testplugin/closelive/shared"

// Block signals entered and waits for release: the call is in flight,
// parked on a channel.
func Block(entered chan<- bool, release <-chan bool) {
	entered <- true
	<-release
}

// Spin is Block, but running rather than parked.
func Spin(entered chan<- bool, release <-chan bool) {
	entered <- true
	for {
		select {
		case <-release:
			return
		default:
		}
	}
}

// Start leaves a goroutine of the plugin's own running until release.
func Start(release <-chan bool, exited chan<- bool) {
	go func() {
		<-release
		exited <- true
	}()
}

// Ask uses the package the plugin shares with the host.
func Ask() int { return shared.Ask() }

var calls int

// Call calls back into the host. The increment keeps the call to f from
// being the last thing Call does.
func Call(f func()) {
	f()
	calls++
}

// Finish starts a goroutine whose last act is to signal done.
func Finish(done chan<- bool) {
	go func() { done <- true }()
}

func main() {}
