// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Close must refuse, with an error and with nothing unloaded, while any
// goroutine is in the plugin (trendvidia/go#68). It used to unmap the
// image regardless, and the goroutine, or the next collection to scan
// its stack, faulted.
//
// The argument selects how a goroutine comes to be in the plugin. Each
// probe requires Close to fail and to name the goroutine, then uses the
// plugin to show that it is still loaded, moves the goroutine out, and
// requires Close to succeed and collections after it to run. It prints
// "closelive: done" last, so the harness can tell a fault from a
// finished run.
package main

import (
	"fmt"
	"os"
	"plugin"
	"runtime"
	"strings"
	"time"

	"testplugin/closelive/shared"
)

var pluginExt = func() string {
	if runtime.GOOS == "windows" {
		return ".dll"
	}
	return ".so"
}()

var p *plugin.Plugin

func main() {
	if len(os.Args) != 2 {
		fail("usage: closelive <probe>")
	}
	time.AfterFunc(2*time.Minute, func() { fail("timed out") })
	open()

	switch probe := os.Args[1]; probe {
	case "blocked", "running":
		name := map[string]string{"blocked": "Block", "running": "Spin"}[probe]
		f := lookup(name).(func(chan<- bool, <-chan bool))
		entered, release, returned := make(chan bool), make(chan bool), make(chan bool)
		go func() {
			f(entered, release)
			returned <- true
		}()
		<-entered
		refused("closelive/plugin." + name)
		release <- true
		<-returned
		closed()

	case "started":
		release, exited := make(chan bool), make(chan bool)
		lookup("Start").(func(<-chan bool, chan<- bool))(release, exited)
		refused("closelive/plugin.Start.func1")
		release <- true
		<-exited
		closed()

	case "callback":
		// The goroutine that calls Close is itself in the plugin.
		lookup("Call").(func(func()))(func() { refused("closelive/plugin.Call") })
		closed()

	case "shared":
		if runtime.GOOS == "windows" {
			// A Windows plugin calls the host's copy of the package,
			// so the goroutine is not in the plugin and may outlive it.
			ask(1)
			closed()
			if n := shared.Ask(); n != 2 {
				fail("the host's shared.Ask() = %d, want 2", n)
			}
			break
		}
		// The plugin is the first to use the package, so the package's
		// goroutine runs the plugin's copy of its code. It never exits,
		// and neither may the plugin be unloaded.
		ask(1)
		refused("closelive/shared.loop")
		ask(2)
		if n := shared.Ask(); n != 3 {
			fail("the host's shared.Ask() = %d, want 3", n)
		}

	case "sharedhost":
		// The workaround for "shared": the host uses the package first.
		if n := shared.Ask(); n != 1 {
			fail("the host's shared.Ask() = %d, want 1", n)
		}
		ask(2)
		closed()
		if n := shared.Ask(); n != 3 {
			fail("the host's shared.Ask() after Close = %d, want 3", n)
		}

	case "finished":
		// A goroutine whose last act in the plugin is to say that it is
		// done may still be on its way out when Close looks. Close must
		// wait for it: without that, about one Close in seven failed.
		done := make(chan bool)
		for i := range 200 {
			finish := lookup("Finish").(func(chan<- bool))
			for range 8 {
				finish(done)
			}
			for range 8 {
				<-done
			}
			if err := p.Close(); err != nil {
				fail("Close %d after the plugin's goroutines finished: %v", i, err)
			}
			open()
		}
		closed()

	default:
		fail("unknown probe %q", probe)
	}
	fmt.Println("closelive: done")
}

func open() {
	var err error
	p, err = plugin.Open("closelive-plugin" + pluginExt)
	if err != nil {
		fail("Open: %v", err)
	}
}

func lookup(name string) plugin.Symbol {
	s, err := p.Lookup(name)
	if err != nil {
		fail("Lookup(%s): %v", name, err)
	}
	return s
}

func ask(want int) {
	if n := lookup("Ask").(func() int)(); n != want {
		fail("the plugin's Ask() = %d, want %d", n, want)
	}
}

// refused requires Close to fail because of a goroutine in fn, and to
// leave the plugin loaded and usable.
func refused(fn string) {
	held := lookup("Finish").(func(chan<- bool))
	err := p.Close()
	if err == nil {
		fail("Close succeeded with a goroutine in %s", fn)
	}
	if msg := err.Error(); !strings.Contains(msg, "goroutine") || !strings.Contains(msg, fn) {
		fail("Close: %q does not name a goroutine in %s", msg, fn)
	}
	done := make(chan bool, 2)
	held(done)
	lookup("Finish").(func(chan<- bool))(done)
	<-done
	<-done
	runtime.GC()
	fmt.Println("refused:", err)
}

func closed() {
	if err := p.Close(); err != nil {
		fail("Close: %v", err)
	}
	for range 10 {
		runtime.GC()
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "closelive: "+format+"\n", args...)
	os.Exit(1)
}
