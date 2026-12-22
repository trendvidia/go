// Copyright 2016 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package plugin implements loading and symbol resolution of Go plugins.
//
// A plugin is a Go main package with exported functions and variables that
// has been built with:
//
//	go build -buildmode=plugin
//
// When a plugin is first opened, the init functions of all packages not
// already part of the program are called. The main function is not run.
// A plugin is initialized once per load, not once per process: repeated
// Opens of an already-loaded path return the existing [Plugin] without
// re-running init, but after [Plugin.Close] unloads it (fork extension),
// a later Open of the same path loads it afresh and runs those init
// functions again.
//
// # Warnings
//
// The ability to dynamically load parts of an application during
// execution, perhaps based on user-defined configuration, may be a
// useful building block in some designs. In particular, because
// applications and dynamically loaded functions can share data
// structures directly, plugins may enable very high-performance
// integration of separate parts.
//
// However, the plugin mechanism has many significant drawbacks that
// should be considered carefully during the design. For example:
//
//   - Plugins are currently supported only on Linux, FreeBSD, macOS,
//     and Windows (amd64, arm64), making them unsuitable for
//     applications intended to be portable.
//
//   - Plugins are poorly supported by the Go race detector. Even simple
//     race conditions may not be automatically detected. See
//     https://go.dev/issue/24245 for more information.
//
//   - Applications that use plugins may require careful configuration
//     to ensure that the various parts of the program be made available
//     in the correct location in the file system (or container image).
//     By contrast, deploying an application consisting of a single static
//     executable is straightforward.
//
//   - Reasoning about program initialization is more difficult when
//     some packages may not be initialized until long after the
//     application has started running.
//
//   - Bugs in applications that load plugins could be exploited by
//     an attacker to load dangerous or untrusted libraries.
//
//   - Runtime crashes are likely to occur unless all parts of the
//     program (the application and all its plugins) are compiled
//     using exactly the same version of the toolchain, the same build
//     tags, and the same values of certain flags and environment
//     variables.
//
//   - Similar crashing problems are likely to arise unless all common
//     dependencies of the application and its plugins are built from
//     exactly the same source code.
//
//   - Together, these restrictions mean that, in practice, the
//     application and its plugins must all be built together by a
//     single person or component of a system. In that case, it may
//     be simpler for that person or component to generate Go source
//     files that blank-import the desired set of plugins and then
//     compile a static executable in the usual way.
//
// For these reasons, many users decide that traditional interprocess
// communication (IPC) mechanisms such as sockets, pipes, remote
// procedure call (RPC), shared memory mappings, or file system
// operations may be more suitable despite the performance overheads.
//
// # Authoring a plugin main package (fork note)
//
// A plugin's main package may declare a `func main`; -buildmode=plugin
// accepts it and does not run it (only package init functions run at
// plugin load). This lets a single package satisfy both a plugin build
// and a stock default `go build ./...` — which requires `func main` to
// link — without a per-plugin build-tag stub. In other words:
//
//	package main
//
//	func Exported() { /* ... */ }
//
//	func main() {} // ignored by -buildmode=plugin; keeps `go build ./...` and go vet green
//
// is a supported, canonical pattern; you do not need a `//go:build`
// stub to drop `func main` out of the plugin build. See trendvidia/go-archive#6.
//
// # Version locking spans all shared packages (fork note)
//
// [Open] rejects a plugin whose build of any package linked into both
// the host and the plugin differs from the host's build of that same
// package — not merely a single toolchain/compiler version. The same
// comparison runs against every already-loaded plugin for packages the
// host does not link (trendvidia/go-archive#24), so two plugins built from
// different sources of one dependency cannot coexist silently: the
// first loader owns the package and later divergent builds are
// refused. The lock surface is every shared package: the runtime,
// google.golang.org/protobuf, and any other dependency the host and
// plugin both link. A standalone plugin build therefore loads only
// when the host resolves an identical dependency graph.
//
// The practical consequence: build the host and the plugin against the
// same resolved module graph. If the host resolves dependencies through
// a go.work overlay or a `replace` directive, the plugin must resolve
// them the same way; the reliable recipe is to build both with
// GOWORK=off against pinned go.mod versions (or both under the same
// workspace) so their per-package build hashes match.
//
// When a mismatch is detected, [Open] reports the offending package and
// both build hashes, naming the already-loaded side, for example:
//
//	plugin was built with a different version of package google.golang.org/protobuf/internal/pragma (plugin build hash 1a2b…, host build hash 9f8e…)
//	plugin was built with a different version of package example.com/shared (plugin build hash 1a2b…, peer /plugins/a build hash 9f8e…)
//
// so the diverging package — and which loaded module holds the stale
// build — is identifiable without decoding the raw loader message. See
// trendvidia/go-archive#7.
//
// # Toolchain ABI fence (fork note)
//
// On Windows, [Open] verifies a go:plugin.abi marker carried by every
// plugin DLL — an export identifying the toolchain generation that
// built it — twice. Before anything is mapped, the candidate file's
// export table is parsed directly, so a binary built by another fork
// or toolchain generation (whose runtime data structures may have a
// different layout) is rejected with a clean error before any of its
// code runs, instead of being loaded and faulting. What the file bytes
// cannot decide — WHICH module LoadLibrary will return — is settled
// after the load, by two checks that cover its two failure modes.
// When the loader hands back an already-mapped module instead of a
// fresh map (detected because the runtime chain did not grow), the
// handle's loader-recorded path is compared with the opened path, and
// a request that resolved to a module from another directory is
// refused with an error naming both paths rather than silently aliased;
// nothing chained in this case, so the handle is freed. Whatever WAS
// freshly mapped also has the marker re-read through GetProcAddress,
// catching a candidate file swapped in between the two reads; by then
// the module's DllMain has chained its moduledata, so that rejection
// refuses the load but leaves the image mapped — detached from the
// runtime chain, so walks starting afterwards do not read it — because
// unloading safely needs the stop-the-world barrier Close takes. A
// walk already under way when the load is refused is not covered: that
// window opens inside the loader, before [Open] regains control. The
// generation number's bump rules live in internal/pluginabi.
// POSIX needs no equivalent: the dynamic linker resolves symbols
// across modules at load time, so incompatible binaries already fail
// there.
package plugin

import (
	"sync"
	_ "unsafe" // for go:linkname
)

// pluginsMu serialises every mutation of plugin state shared across
// goroutines: the plugins path cache below, and — critically — the
// runtime's moduledata chain. The chain is APPENDED to by
// runtime.addmoduledata, which runs lock-free from a module
// constructor inside dlopen/LoadLibrary while open() holds
// pluginsMu; it is UNLINKED by Plugin.Close (runtime pluginClose).
// closePlugin therefore holds pluginsMu for its whole body so the
// unlink (and its lastmoduledatap fixup) can never interleave with
// a concurrent Open's append. Lock order: pluginsMu, then runtime
// locks (canonicalSymsLock, itabLock) — the same order open()'s
// lastmoduleinit establishes.
var (
	pluginsMu sync.Mutex
	plugins   map[string]*Plugin
)

// closedErr is the p.err sentinel a completed [Plugin.Close] writes.
// It is distinguishable from a load failure — every other p.err value
// is a diagnostic from open — which is what lets open's cached-entry
// path tell "this load failed" from "this plugin was closed".
const closedErr = "closed"

// Plugin is a loaded Go plugin.
type Plugin struct {
	pluginpath string
	err        string        // set if plugin failed to load, or closedErr once closed
	loaded     chan struct{} // closed when loaded
	syms       map[string]any
	// funcDescriptors are heap-allocated 1-word holders, one per
	// function symbol returned by Lookup; each holds the dlsym'd
	// code address and is the data pointer of the user's func
	// value. At Close, the runtime overwrites *each holder with
	// the address of runtime.pluginClosedFuncStub so a held call
	// through that Lookup value panics with a recognisable
	// message instead of jumping into what dlclose has just
	// unmapped. The protection covers Lookup results only; see
	// [Plugin.Close] for the unprotected reference classes.
	funcDescriptors []*uintptr
	// handle is the platform dlopen handle (or 0 in stub builds /
	// failed-load entries). Plugin.Close passes this to the
	// platform unloadPlugin path which calls dlclose, releasing
	// the OS-level mapping after the runtime side has rewritten
	// every Lookup-obtained descriptor to a panic stub. Handles are not
	// reused across re-opens: each successful Open obtains a fresh
	// handle from dlopen.
	handle uintptr
}

// Open opens a Go plugin.
// If a path has already been opened, then the existing *[Plugin] is returned.
// It is safe for concurrent use by multiple goroutines.
//
// "Already been opened" is decided by the path as given, after the
// platform's own canonicalisation. On Windows that expands 8.3
// short-name components and the case of every component it resolves,
// but not the drive letter, so opening a plugin as `c:\dir\p.dll`
// after `C:\dir\p.dll` is not recognised as the same path and fails
// rather than returning the open plugin. Case is deliberately not
// folded, because a directory with the NTFS per-directory
// case-sensitivity flag really can hold two files whose names differ
// only in case (trendvidia/go-archive#100). A program that may spell a path
// more than one way should canonicalise it once and open it by that
// spelling.
func Open(path string) (*Plugin, error) {
	return open(path)
}

// Lookup searches for a symbol named symName in plugin p.
// A symbol is any exported variable or function.
// It reports an error if the symbol is not found.
// It is safe for concurrent use by multiple goroutines.
//
// Unlike [Plugin.Close], Lookup accepts a struct copy of the value
// [Open] returned (q := *p; q.Lookup("F")) as long as the plugin is
// still open: closing through a copy would be ambiguous about which
// registration is being retired, whereas reading a live plugin
// through a copy is well-defined, so Lookup resolves the copy back
// to the registration Open cached and reads that. This is Lookup's
// rule, not a package-wide one: [Plugin.HasDependents] and
// [Plugin.Dependents] still report false and nil for a copy, as
// their own documentation says.
//
// Once the plugin has been closed, Lookup returns an error on the
// copy just as it does on the original; it never reads the copy's
// stale symbol table, nor a path that Close has unmapped
// (trendvidia/go-archive#64). The error names the plugin only when the value
// records a completed Close, which is exactly when its path has been
// cloned into host memory; a copy taken before the original's Close
// still holds a path into the unmapped image, so its error names no
// path rather than fault while being formatted. A value Open never
// handed out — a zero Plugin, for instance — returns an error too,
// and likewise names no path.
//
// A nil *Plugin is not one of those values. Lookup dereferences its
// receiver, so on every platform that supports plugins a nil one
// panics rather than returning an error; [Plugin.Close], which is a
// documented no-op on nil, is the exception, not the rule.
func (p *Plugin) Lookup(symName string) (Symbol, error) {
	return lookup(p, symName)
}

// Close marks the plugin closed and releases its internal runtime
// state. Returns an error and leaves the plugin loaded if any other
// plugin currently holds canonicalised references into this plugin
// (see [Plugin.Dependents]); the caller must Close those plugins
// first.
//
// Close also returns an error and leaves the plugin loaded if any
// goroutine is in the plugin: one that is in a call into it, or that
// the plugin's code started and that has not exited. The error names
// one such goroutine. Close first waits up to 100 milliseconds for
// them to leave, so a goroutine that has just said it is done does not
// make it fail. The plugin is unchanged after such an error, and Close
// can be called again once the goroutine has gone.
//
// After a successful Close, [Plugin.Lookup] returns an error. The
// protection Close provides depends on how a reference into the
// plugin was obtained:
//
//   - Function values returned by [Plugin.Lookup] remain safe to
//     call: each call panics instead of executing plugin code. The
//     panic value is the string "plugin: function value invoked
//     after Plugin.Close" (not an error), and it is recoverable.
//
//   - Any other reference has no protection: closures returned by
//     calls into the plugin, function values reached through such
//     closures, and pointers to the plugin's variables all point at
//     memory the OS unmaps during Close. Using one after Close
//     faults unrecoverably (the process dies even under defer/
//     recover).
//
// Close reserves the address range the image occupied, so a later
// Open cannot be placed over it. A stale reference therefore faults
// rather than silently addressing whatever the next plugin puts at
// that address — which, since a new version of a plugin lays its data
// out differently, need not even be the same variable. The reservation
// costs address space and nothing else; it holds no memory.
//
// # Upgrading a plugin
//
// Replacing a loaded plugin with a new build is Close followed by
// Open, and it is safe when the host holds nothing that points into
// the old image. Two rules are enough:
//
//   - Reach the plugin only through function values obtained from
//     [Plugin.Lookup]. Those are the references Close protects, so one
//     left over from the previous version panics recoverably instead
//     of running freed code.
//
//   - Exchange only types the HOST defines, or types from packages
//     both sides import. A value whose type belongs to the plugin
//     carries method code and type descriptors that live in the
//     plugin's image; the value itself survives Close, but calling a
//     method on it afterwards faults.
//
// A host that follows both can upgrade a plugin repeatedly with no
// unsafe reference to drop first. One that caches &pluginVar, or holds
// a closure a plugin call returned, must release it before Close, and
// nothing in this package can check that for it.
//
// The plugin's goroutines must exit, and calls into the plugin return,
// before Close can succeed. A host need do nothing about goroutines the
// Go runtime starts for itself, such as the garbage collector's, even
// when the plugin's code was what caused them to start. On Unix, though,
// a plugin carries its own copy of the other packages it shares with the
// host, and a goroutine that such a package starts when the plugin first
// uses it belongs to the plugin. If it never exits, the plugin cannot be
// closed; a host avoids that by using the package before it opens the
// plugin. Package os/signal is one: its goroutines start at the first
// Notify.
//
// Close looks at goroutines only. A thread that C code started in the
// plugin, or a timer that will call a function of the plugin's, is not
// seen, and faults after Close.
//
// Close reports an error, and unloads nothing, for a Plugin value
// that [Open] did not hand out: a zero plugin.Plugin{}, and equally
// a struct copy of an opened Plugin, since closing a copy would
// unmap the image while the original stayed live in Open's cache.
// A rejected value is not marked closed, so a repeated Close keeps
// reporting the same error. Close on a nil *Plugin is a no-op and
// returns nil.
func (p *Plugin) Close() error {
	return closePlugin(p)
}

// HasDependents reports whether any other plugin currently holds
// canonicalised references into p. For a Plugin returned by [Open],
// false means [Plugin.Close] will not be refused for dependents;
// Close rejects a Plugin that Open did not hand out whatever this
// reports, since such a value names no loaded plugin at all.
//
// A Plugin that Open did not hand out — a zero value, or a struct
// copy of an opened Plugin — reports false, as does one that has
// already been closed.
func (p *Plugin) HasDependents() bool {
	return pluginHasDependents(p.snapshotPath())
}

// Dependents returns the pluginpaths of plugins that currently
// reference exported symbols from p. The application must Close
// those plugins (or release their references) before Closing p.
//
// The returned slice is a snapshot; concurrent loads or closes may
// invalidate it, but the strings in it are owned by the caller and
// stay readable after the plugins they name are closed. The host
// program (the main executable) is omitted from the list since it
// does not Unload.
//
// A Plugin that Open did not hand out — a zero value, or a struct
// copy of an opened Plugin — returns nil, as does one that has
// already been closed.
func (p *Plugin) Dependents() []string {
	return pluginDependents(p.snapshotPath())
}

// snapshotPath returns a host-owned copy of p.pluginpath taken
// under pluginsMu, or "" for a value that names no loaded plugin.
//
// closePlugin rewrites the field under the mutex (it clones the
// bytes out of the plugin's RODATA before dlclose unmaps them), so
// an unlocked read races the write (trendvidia/go-archive#36). Locking the
// read alone is not enough: the caller runs the runtime hook after
// the mutex is dropped, so a Close completing in that window leaves
// the returned header pointing into RODATA that dlclose has since
// unmapped, and runtime.findPluginModule's string comparison
// dereferences it as soon as a surviving module's pluginpath has
// the same length. Cloning inside the critical section detaches the
// value from the mapping, which keeps the runtime hook outside the
// critical section, so canonicalSymsLock is never taken while
// pluginsMu is held (lock order at pluginsMu's doc comment).
//
// The clone is what makes the identity check mandatory rather than
// tidy: it copies len(pluginpath) bytes unconditionally, so it
// dereferences a header the caller may no longer own. Only while p
// is in the plugins cache are those bytes guaranteed mapped —
// closePlugin holds pluginsMu from the guard through unloadPlugin's
// dlclose and cache removal, so a cached entry cannot be unmapped
// under us. Everything else (a zero value, a struct copy of an
// opened Plugin, an already-closed plugin unloadPlugin evicted)
// names no loaded plugin, and its pluginpath may point into an
// image dlclose has already unmapped; cloning that faults. ""
// is what findPluginModule refuses, so both accessors report no
// dependents for such a value instead of dying.
//
// Unlocking via defer so a nil-receiver panic here releases
// pluginsMu instead of wedging every later Open/Lookup/Close, as
// lookup does for the same reason.
func (p *Plugin) snapshotPath() string {
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	if !openedByOpen(p) {
		return ""
	}
	return cloneString(p.pluginpath)
}

// pluginHasDependents, pluginDependents, and pluginClose are
// defined in package runtime and linked here via go:linkname.

//go:linkname pluginHasDependents
func pluginHasDependents(pluginpath string) bool

//go:linkname pluginDependents
func pluginDependents(pluginpath string) []string

// pluginClose also reports the address range the module occupied, so
// unloadPlugin can reserve it once the image is unmapped and the loader
// cannot hand it to the next plugin (trendvidia/go-archive#122, trendvidia/go-archive#123). Zero on
// any path that returns an error.
//
//go:linkname pluginClose
func pluginClose(pluginpath string, funcDescriptors []*uintptr) (errstr string, base, size uintptr)

// syncBeforeUnmap is a runtime stop-the-world barrier taken between the
// moduledata unlink in pluginClose and unmapping the plugin image in
// unloadPlugin, so a GC mark worker cannot be scanning the plugin's
// data/bss roots when dlclose/FreeLibrary frees those pages. Defined in
// package runtime.
//
//go:linkname syncBeforeUnmap
func syncBeforeUnmap()

// closePlugin is the platform-independent half of Plugin.Close. It
// runs in three ordered phases:
//
//  1. Runtime side (pluginClose): rewrites the closure descriptors
//     the runtime can reach — the static ones emitted into the
//     plugin's .noptrdata (found via canonicalSyms) and the
//     per-Lookup heap holders threaded through funcDescriptors — to
//     runtime.pluginClosedFuncStub. Closures created at runtime
//     inside the plugin and returned to the host are registered
//     nowhere and stay unprotected (see [Plugin.Close]). Also
//     removes the module's canonicalSyms entries and unlinks
//     moduledata.
//
//  2. Platform side (unloadPlugin): dlclose / FreeLibraryEx. The OS
//     unmaps the plugin's text and data. Func values obtained via
//     [Lookup] remain safe to call: phase 1 already redirected their
//     descriptors at the panic stub. Any other reference class has
//     no protection and faults unrecoverably if used from here on.
//
//  3. Marker: clear syms/funcDescriptors and set err to closedErr so
//     repeated Close calls are no-ops. Since trendvidia/go-archive#64 the
//     marker that makes a subsequent Lookup fail is err, never the
//     nil syms map: lookup reads syms off the CACHED entry, and
//     phase 2's cache cleanup has already evicted this one, so
//     liveOrigin resolves p to no live plugin and lookup returns
//     "plugin is closed". In the one case where the entry survives
//     phase 2 — unloadPlugin FAILED and left it cached — it is
//     again err == closedErr, not the nil map, that liveOrigin
//     rejects it by. Nilling syms and funcDescriptors is therefore
//     about dropping the package's own references into the unmapped
//     image (so the GC can collect the Symbol values and descriptor
//     holders), not about gating Lookup.
//
// The phase ordering is load-bearing: phase 1 reads and writes the
// plugin's still-mapped descriptor pages; doing it after phase 2
// would fault. Phase 2 cannot precede phase 1 for the same reason
// (descriptors gone, held callers would jump into unmapped text).
//
// Concurrent Close + held-call: phase 1 stops the world, and refuses
// if any goroutine has a frame in the plugin (trendvidia/go#68). It
// rewrites the descriptors in the same stop, so a call through a
// Lookup value that starts later reaches the panic stub. One gap is
// left: a goroutine stopped between loading the code pointer from the
// descriptor and calling it has no frame in the plugin to be seen by.
func closePlugin(p *Plugin) error {
	if p == nil {
		return nil
	}
	// Hold pluginsMu for the entire close so the moduledata-chain
	// unlink in pluginClose cannot interleave with a concurrent
	// Open's addmoduledata append (see pluginsMu's doc comment),
	// and so p.err / the path-cache entry change atomically with
	// respect to open()'s cached-entry check.
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	if p.err != "" {
		// Already closed (or failed to load); idempotent return.
		return nil
	}
	// Only the *Plugin Open handed out may be closed, and openedByOpen
	// is what decides it — the field test beside it only catches the
	// cheapest spelling of the misuse. Plugin is an exported struct, so
	// plugin.Plugin{} / new(plugin.Plugin) compile anywhere; such a
	// value has pluginpath == "" and loaded == nil. The host
	// executable's moduledata also has pluginpath == "" (the linker
	// only emits go:link.thispluginpath under -buildmode=plugin), so
	// handing "" to pluginClose would select the HOST module, mark it
	// bad and empty activeModules() — the next GC then has no roots and
	// no way to resolve PCs, and the process dies silently with exit
	// status 0 (trendvidia/go-archive#35). The runtime refuses pluginpath == ""
	// independently; this check turns the misuse into an error before
	// the runtime is involved.
	//
	// A struct COPY of an opened Plugin (q := *p) passes both field
	// tests, so neither would stop it: closing the copy tears the
	// runtime state down and unmaps the image, then nils the COPY's
	// syms and sets the COPY's err, leaving Open's cached original with
	// err == "" and a syms map full of addresses the OS has unmapped.
	// unloadPlugin's cache cleanup misses it too (it deletes by
	// *Plugin identity), so the next Open of that path short-circuits
	// on the stale entry and hands those addresses back. Identity is
	// the only test that catches this.
	//
	// The refusal formats "" rather than p.pluginpath, and that is
	// not cosmetic: for a copy taken before the original's Close,
	// the copy still holds the pre-clone header into the plugin's
	// RODATA, which dlclose has since unmapped. pluginError.Error
	// concatenates the path, so naming it would fault inside the
	// very error this guard exists to hand back — on the path
	// Plugin.Close's doc tells callers to inspect. A value that did
	// not come from Open has no path worth naming anyway.
	if p.loaded == nil || p.pluginpath == "" || !openedByOpen(p) {
		return pluginErr("Close", "", "plugin was not opened by plugin.Open")
	}
	// p.pluginpath's bytes live in the plugin's RODATA — dlclose in
	// phase 2 unmaps that memory, leaving the string header dangling.
	// Anything that reads p.pluginpath after Close (e.g. lookup()'s
	// "symbol not found in <path>" error path) would then fault.
	// Clone into host memory before phase 1 so the field stays
	// usable for diagnostics, and so pluginErr below — which also
	// formats with p.pluginpath — works after a unloadPlugin failure.
	p.pluginpath = cloneString(p.pluginpath)
	// pluginClose reports the range the module occupied as it tears
	// it down; unloadPlugin reserves it after the unmap so the loader
	// cannot reuse it (trendvidia/go-archive#122, trendvidia/go-archive#123).
	errstr, imgBase, imgSize := pluginClose(p.pluginpath, p.funcDescriptors)
	if errstr != "" {
		return pluginErr("Close", p.pluginpath, errstr)
	}
	// Stop-the-world barrier between the moduledata unlink above and the
	// image unmap below: ensures no GC mark worker is still scanning the
	// plugin's data/bss roots (via markroot's activeModules() walk) when
	// unloadPlugin's dlclose/FreeLibrary frees those pages. Without it,
	// a worker holding the pre-unlink module slice faults on the unmapped
	// memory (a windows/amd64 Plugin.Close access violation in markroot).
	syncBeforeUnmap()
	if err := unloadPlugin(p, imgBase, imgSize); err != nil {
		// Runtime state is already torn down. Surface the dlclose
		// error but mark the plugin closed regardless: re-trying
		// Close would no-op (p.err is set below) and the OS
		// handle, if it survived dlclose's failure, is leaked
		// rather than retried.
		p.syms = nil
		p.funcDescriptors = nil
		p.err = closedErr
		return pluginErr("Close", p.pluginpath, err.Error())
	}
	p.syms = nil
	p.funcDescriptors = nil
	p.handle = 0
	p.err = closedErr
	return nil
}

// openedByOpen reports whether p is the *Plugin that Open cached for
// some path — the only kind of value Close may act on, and the only
// kind whose pluginpath bytes are known to still be mapped (see
// snapshotPath). Matching by
// pointer identity, not by path, is what distinguishes the cached
// original from a struct copy of it; unloadPlugin's cache cleanup
// scans the same map the same way. The map holds one entry per
// opened path, so the walk is over a handful of entries.
//
// Caller holds pluginsMu.
func openedByOpen(p *Plugin) bool {
	for _, q := range plugins {
		if q == p {
			return true
		}
	}
	return false
}

// liveOrigin resolves p to the *Plugin that Open cached for its
// path, provided that plugin is still open, and returns nil
// otherwise. It is what lets lookup honour a struct copy of a live
// plugin without ever reading the copy's own syms or pluginpath: a
// copy (q := *p) shares the original's loaded channel, and channels
// compare by identity, so the cache walk finds the original from the
// copy's header alone. Both hazards the copy carries after the
// original's Close — a syms map whose keys are strings built over
// the unmapped symbol table, and a pluginpath header into unmapped
// RODATA — are avoided by never dereferencing either on p; the
// caller reads them off the returned cached entry, whose bytes are
// guaranteed mapped while pluginsMu is held (see snapshotPath).
//
// After Close, unloadPlugin evicts the original from the cache, so a
// copy that outlives it matches nothing and resolves to nil; a
// re-Open of the same path gets a fresh loaded channel, so the stale
// copy keeps resolving to nil rather than to the new load. An entry
// whose err is set (a failed load, or a Close whose unloadPlugin
// failed and left it cached) is not live and resolves to nil too.
// The zero Plugin has loaded == nil and matches nothing.
//
// Caller holds pluginsMu.
func liveOrigin(p *Plugin) *Plugin {
	if p.loaded == nil {
		return nil
	}
	for _, q := range plugins {
		if q == p || q.loaded == p.loaded {
			if q.err != "" {
				return nil
			}
			return q
		}
	}
	return nil
}

// lookupClosedErr is the error lookup returns for a *Plugin that
// names no open plugin. p.pluginpath is named only when p.err
// records a completed Close: closePlugin clones the field into host
// memory before unmapping the image, so on the original (and on a
// copy taken after Close) the bytes are readable. Any other value —
// a copy taken before the original's Close, or one Open never handed
// out — may hold a header into unmapped RODATA, so the error names
// no path rather than fault while being formatted.
//
// Caller holds pluginsMu.
func lookupClosedErr(p *Plugin) error {
	if p.err == closedErr {
		return pluginErr("Lookup", p.pluginpath, "plugin is closed")
	}
	return pluginErr("Lookup", "", "plugin is closed or was not opened by plugin.Open")
}

// pluginErr formats an error from a plugin operation. Kept simple
// and dependency-free so it works in stub builds too.
func pluginErr(op, path, msg string) error {
	return &pluginError{op: op, path: path, msg: msg}
}

// cloneString returns a copy of s whose backing bytes are
// freshly heap-allocated host memory, independent of any mapping s
// may have been spliced from. The plugin pkg uses this on Close to
// detach pluginpath from the plugin's RODATA before dlclose unmaps
// that page. Equivalent to strings.Clone, reinlined here so the
// plugin package keeps its small (errors-only) dependency surface.
func cloneString(s string) string {
	if len(s) == 0 {
		return ""
	}
	b := make([]byte, len(s))
	copy(b, s)
	return string(b)
}

type pluginError struct {
	op, path, msg string
}

func (e *pluginError) Error() string {
	return "plugin." + e.op + `("` + e.path + `"): ` + e.msg
}

// A Symbol is a pointer to a variable or function.
//
// For example, a plugin defined as
//
//	package main
//
//	import "fmt"
//
//	var V int
//
//	func F() { fmt.Printf("Hello, number %d\n", V) }
//
// may be loaded with the [Open] function and then the exported package
// symbols V and F can be accessed
//
//	p, err := plugin.Open("plugin_name.so")
//	if err != nil {
//		panic(err)
//	}
//	v, err := p.Lookup("V")
//	if err != nil {
//		panic(err)
//	}
//	f, err := p.Lookup("F")
//	if err != nil {
//		panic(err)
//	}
//	*v.(*int) = 7
//	f.(func())() // prints "Hello, number 7"
type Symbol any
