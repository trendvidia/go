// Copyright 2016 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package runtime

import (
	"internal/abi"
	"internal/stringslite"
	"unsafe"
)

// plugin_validatePluginPkghashes validates a freshly-loaded Windows
// plugin's per-package fingerprints against every module already in
// the address space: the host first, then any loaded peer plugin.
// addr is the address of the plugin's go:plugin.pkghashes export — a
// slice header (ptr, len, cap) referencing the plugin's
// go:link.pkghashes carrier (a []modulehash).
//
// For each candidate entry we look up the same package in
// firstmoduledata.pkghashes (the host's carrier, populated by symtab.go
// for hosts that import the plugin package) and compare linktimehash;
// a difference names the host as the stale side. If the host does not
// link the package at all, the entry is compared against every other
// loaded module's own pkghashes (trendvidia/go-archive#24): two plugins built
// from different sources of a host-absent package must not both load,
// because the cross-module binding machinery (canonicalSyms /
// userDataInit, keyed by bare symbol name) would silently converge the
// second loader onto the first loader's instance. On linux/darwin this
// peer fence comes for free — ld.so rebinds each pkghash.runtimehash
// pointer to the first definition in the global namespace, which
// plugin_lastmoduleinit then compares against — but Windows PE has no
// equivalent, so the scan here replaces it.
//
// A mismatch returns an error string naming the offending package and
// both sides' fingerprints; absent everywhere is OK.
//
// Empty addr (plugin built with an older toolchain that lacks the
// export) returns "" so loading proceeds without a check, matching the
// pre-fix behavior.
//
//go:linkname plugin_validatePkghashes plugin.validatePkghashes
func plugin_validatePkghashes(addr uintptr) (errstr, pluginpath string) {
	if addr == 0 {
		return "", ""
	}
	hdr := (*[3]uintptr)(unsafe.Pointer(addr))
	n := hdr[1]
	if n == 0 {
		return "", ""
	}
	pluginEntries := unsafe.Slice((*modulehash)(unsafe.Pointer(hdr[0])), int(n))
	// The candidate is already chained — its DllMain ran addmoduledata
	// before this check (open() verified the chain grew across
	// LoadLibrary, so the newest node is this plugin's). It is the last
	// non-bad module: exclude it from the peer scan below, and identify
	// it for detachment on mismatch.
	var cand *moduledata
	for pmd := firstmoduledata.next; pmd != nil; pmd = pmd.next {
		if !pmd.bad {
			cand = pmd
		}
	}
	var mismatchPkg, pluginHash, otherHash, peerPath string
	for i := range pluginEntries {
		e := &pluginEntries[i]
		hostHas := false
		for j := range firstmoduledata.pkghashes {
			h := &firstmoduledata.pkghashes[j]
			if h.modulename != e.modulename {
				continue
			}
			hostHas = true
			if h.linktimehash != e.linktimehash {
				mismatchPkg, pluginHash = e.modulename, e.linktimehash
				otherHash = h.linktimehash
			}
			break
		}
		if mismatchPkg != "" {
			break
		}
		if hostHas {
			continue
		}
		// Host-absent: compare against loaded peers (trendvidia/go-archive#24).
		for pmd := firstmoduledata.next; pmd != nil; pmd = pmd.next {
			if pmd.bad || pmd == cand {
				continue
			}
			for k := range pmd.pkghashes {
				ph := &pmd.pkghashes[k]
				if ph.modulename == e.modulename && ph.linktimehash != e.linktimehash {
					mismatchPkg, pluginHash = e.modulename, e.linktimehash
					otherHash, peerPath = ph.linktimehash, pmd.pluginpath
					break
				}
			}
			if mismatchPkg != "" {
				break
			}
		}
		if mismatchPkg != "" {
			break
		}
	}
	if mismatchPkg == "" {
		return "", ""
	}
	// Name which already-loaded module holds the divergent build:
	// "host", or the peer plugin's path.
	side := "host"
	if peerPath != "" {
		side = "peer " + peerPath
	}
	msg := pluginVersionMismatchMsg(mismatchPkg, pluginHash, side, otherHash)
	// Mark the just-loaded plugin's moduledata as bad and detach it
	// from the chain. resolveTypeOff / resolveNameOff / textOff in
	// runtime/type.go skip bad modules so the half-initialized typemap
	// of a rejected plugin doesn't poison subsequent reflect
	// operations; detaching goes further so the caller can FreeLibrary
	// the rejected DLL (trendvidia/go-archive#26) without leaving dangling
	// chain entries — the moduledata lives inside the DLL's image.
	// Nothing registered this module under canonicalSyms/pkgOwners
	// (validation precedes plugin_lastmoduleinit), so there is nothing
	// else to unwind. Caller holds pluginsMu, which serialises chain
	// mutation against concurrent loads.
	if cand != nil {
		cand.bad = true
		detachModule(cand)
		modulesinit()
		return msg, cand.pluginpath
	}
	return msg, ""
}

// plugin_rejectChainedModule unlinks everything a refused LoadLibrary
// chained, and rebuilds activeModules without it. prevTail is the
// caller's pre-load chainTail snapshot: every node after it was
// appended by the load being refused, so truncating the chain there
// removes exactly that load's residue.
//
// Identification is POSITIONAL, and that is the whole point. The
// pkghash path can find its candidate by scanning for the last non-bad
// module, because a module that reached that check already passed the
// ABI fence and therefore has this host's moduledata layout. Here the
// premise is the opposite one: pluginabi.Version bumps precisely when
// moduledata layout assumptions change, so the rejected node's fields
// are NOT at host offsets. Reading its bad or next word — let alone
// writing bad into it — would interpret foreign memory at host offsets,
// which is the fatal-fault hazard the fence exists to prevent, not a
// step in cleaning it up. prevTail, by contrast, is the host module or
// a plugin that already passed the fence, so prev.next is a field this
// host may read and write. Marking bad is unnecessary as well as
// unsafe: bad only ever suppresses nodes that are still ON the chain
// (symtab.go, type.go), and after the truncation this one is not.
//
// Truncating rather than detaching one node also handles a load that
// chained more than one module (a plugin whose own imports are
// plugins): every node the refused load contributed goes, not just the
// last. lastmoduledatap moves back to prevTail with it, so the next
// real load links onto the live chain instead of behind it.
//
// Unlike the pkghash path this does NOT precede a FreeLibrary: the
// rejected image stays mapped (unmapping safely needs syncBeforeUnmap,
// which package plugin takes only for pkghash rejections), so no GC
// barrier is needed here either. Detaching does not close the window
// that opened at DllMain: a goroutine that already loaded the node into
// a local keeps walking it, and the chain is walked without pluginsMu
// (symtab.go, type.go, mfinal.go, stkframe.go). What this bounds is
// every walk that STARTS after the truncation.
//
// A zero prevTail, or a chain that did not grow past it, is a no-op, so
// a mis-timed call degrades to the pre-fix behaviour rather than
// detaching an innocent module.
//
// Caller holds pluginsMu (as open does), which serialises chain
// mutation against concurrent loads and closes.
//
//go:linkname plugin_rejectChainedModule plugin.rejectChainedModule
func plugin_rejectChainedModule(prevTail uintptr) {
	if prevTail == 0 {
		return
	}
	prev := (*moduledata)(unsafe.Pointer(prevTail))
	if prev.next == nil {
		return
	}
	prev.next = nil
	lastmoduledatap = prev
	modulesinit()
}

// plugin_chainGrew reports whether prevTail — plugin.Open's
// pre-LoadLibrary chainTail snapshot — has a successor. It is the
// post-load half of the chain-growth check and deliberately reads ONE
// word: prevTail.next. prevTail is the host module or a plugin that
// already passed the ABI fence, so its layout is this host's; the node
// a load appended after it has not been judged yet, and walking to the
// new tail (plugin_chainTail) would read that node's next word at host
// offsets — exactly the foreign-layout dereference the fence exists to
// prevent, taken before the fence has run. A zero prevTail reports no
// growth, matching plugin_rejectChainedModule's no-op.
//
// Caller holds pluginsMu (as open does).
//
//go:linkname plugin_chainGrew plugin.chainGrew
func plugin_chainGrew(prevTail uintptr) bool {
	if prevTail == 0 {
		return false
	}
	return (*moduledata)(unsafe.Pointer(prevTail)).next != nil
}

// pluginVersionMismatchMsg formats the plugin.Open version-lock error.
// The version lock spans every package linked into both host and
// plugin — not just govm's CompilerVersion — so a bare package name is
// often not enough to diagnose which side is stale. We name the
// package and both build fingerprints so a standalone plugin build
// that resolved a package differently from an already-loaded module is
// diagnosable without decoding the raw plugin.Open message or
// re-deriving hashes by hand. See trendvidia/go-archive#7 and trendvidia/go-archive#24.
//
// side names the already-loaded holder of the divergent build:
// "host" for the host carrier, "peer <pluginpath>" when a previously-
// loaded plugin owns it (trendvidia/go-archive#24), or "loaded" where the
// check cannot tell which module a rebound runtimehash pointer
// resolved against (the POSIX path in plugin_lastmoduleinit).
//
// linktimehash carries the raw package fingerprint bytes (see the
// linker's go:link.pkghash emission in cmd/link/internal/ld/symtab.go),
// which are not printable, so both are rendered as hex.
func pluginVersionMismatchMsg(pkg, pluginHash, side, hash string) string {
	return "plugin was built with a different version of package " + pkg +
		" (plugin build hash " + pkghashHex(pluginHash) +
		", " + side + " build hash " + pkghashHex(hash) + ")"
}

// pkghashHex renders a raw package fingerprint (the byte string carried
// in modulehash.linktimehash / *runtimehash) as lowercase hex for use
// in diagnostics. The fingerprints are raw bytes rather than text, so
// they must be encoded before appearing in an error message.
func pkghashHex(s string) string {
	const digits = "0123456789abcdef"
	b := make([]byte, 0, len(s)*2)
	for i := 0; i < len(s); i++ {
		b = append(b, digits[s[i]>>4], digits[s[i]&0xf])
	}
	return string(b)
}

//go:linkname plugin_lastmoduleinit plugin.lastmoduleinit
func plugin_lastmoduleinit() (path string, syms map[string]any, initTasks []*initTask, errstr string) {
	var md *moduledata
	for pmd := firstmoduledata.next; pmd != nil; pmd = pmd.next {
		if pmd.bad {
			md = nil // we only want the last module
			continue
		}
		md = pmd
	}
	if md == nil {
		throw("runtime: no plugin module data")
	}
	if md.pluginpath == "" {
		throw("runtime: plugin has empty pluginpath")
	}
	if md.typemap != nil {
		return "", nil, nil, "plugin already loaded"
	}

	for _, pmd := range activeModules() {
		if pmd.pluginpath == md.pluginpath {
			md.bad = true
			return "", nil, nil, "plugin already loaded"
		}

		if inRange(pmd.text, pmd.etext, md.text, md.etext) ||
			inRange(pmd.bss, pmd.ebss, md.bss, md.ebss) ||
			inRange(pmd.data, pmd.edata, md.data, md.edata) ||
			inRange(pmd.types, pmd.etypes, md.types, md.etypes) {
			println("plugin: new module data overlaps with previous moduledata")
			println("\tpmd.text-etext=", hex(pmd.text), "-", hex(pmd.etext))
			println("\tpmd.bss-ebss=", hex(pmd.bss), "-", hex(pmd.ebss))
			println("\tpmd.data-edata=", hex(pmd.data), "-", hex(pmd.edata))
			println("\tpmd.types-etypes=", hex(pmd.types), "-", hex(pmd.etypes))
			println("\tmd.text-etext=", hex(md.text), "-", hex(md.etext))
			println("\tmd.bss-ebss=", hex(md.bss), "-", hex(md.ebss))
			println("\tmd.data-edata=", hex(md.data), "-", hex(md.edata))
			println("\tmd.types-etypes=", hex(md.types), "-", hex(md.etypes))
			throw("plugin: new module data overlaps with previous moduledata")
		}
	}
	for _, pkghash := range md.pkghashes {
		if pkghash.linktimehash != *pkghash.runtimehash {
			md.bad = true
			return "", nil, nil, pluginVersionMismatchMsg(pkghash.modulename, pkghash.linktimehash, "loaded", *pkghash.runtimehash)
		}
	}

	// Register the HOST's data exports before anything canonicalises
	// the new module's slots (trendvidia/go-archive#106). userDataInit only
	// ever runs for a freshly loaded plugin, so the host's udexports
	// carrier — which the linker has always emitted — was never read,
	// and the host could not own a canonical name. That is invisible
	// for a package the host links, because the plugin's references to
	// it are bound to the host through the PE import library and the
	// plugin defines no copy to register; it is NOT invisible for
	// funcvals, where a plugin emits its own `pkg.Fn·f` even when
	// pkg.Fn's body is the host's, and that copy holds the address of
	// the plugin's IAT thunk.
	//
	// Ordering is the point: funcptrsinit below is what rewrites the
	// new module's funcptr slots, and first-loader-wins means whoever
	// registered a name first owns it. The host has to be in
	// canonicalSyms by then or the plugin's own funcval wins and
	// nothing changes.
	//
	// Done here rather than at startup because canonicalSyms is
	// otherwise never built in a process that loads no plugin, and the
	// host's export table runs to thousands of names — every Windows
	// program would pay to build a map nothing reads.
	lock(&canonicalSymsLock)
	registerHostExports()
	unlock(&canonicalSymsLock)

	// Initialize the freshly loaded module.
	modulesinit()
	funcptrsinit()
	typelinksinit()
	typeptrsinit(md)

	// L3.b cross-module wiring under canonicalSymsLock:
	//   - userDataInit: register this module's user-package data
	//     exports as canonical and rewrite its `__imp_X` import slots
	//     to point at the canonical instance when it lives elsewhere.
	//   - userDataAddrsInit: rewrite data words that statically embed
	//     a user-package global's address to *(__imp_ slot)+addend —
	//     canonical only once userDataInit has run.
	//   - recordPkgDependencies: package-level (pkg path, linktimehash)
	//     ownership tracking — the safety-net for Plugin.Close that
	//     covers symbol kinds (types, function bodies) which the
	//     symbol-level walks above don't directly canonicalise.
	lock(&canonicalSymsLock)
	userDataInit(md)
	userDataAddrsInit(md)
	recordPkgDependencies(md)
	unlock(&canonicalSymsLock)

	pluginftabverify(md)
	moduledataverify1(md)

	lock(&itabLock)
	addModuleItabs(md)
	unlock(&itabLock)

	// Redirect go.itabptr.X slots to canonical itabs. Must run AFTER
	// itabAdd above so getitab finds existing entries, and AFTER
	// typeptrsinit so itab Inter/Type canonicalize through typemap.
	itabptrsinit(md)

	// Build a map of symbol names to symbols. Here in the runtime
	// we fill out the first word of the interface, the type. We
	// pass these zero value interfaces to the plugin package,
	// where the symbol value is filled in (usually via cgo).
	//
	// Because functions are handled specially in the plugin package,
	// function symbol names are prefixed here with '.' to avoid
	// a dependency on the reflect package.
	syms = make(map[string]any, len(md.ptab))
	for _, ptab := range md.ptab {
		symName := resolveNameOff(unsafe.Pointer(md.types), ptab.name)
		t := toRType((*_type)(unsafe.Pointer(md.types))).typeOff(ptab.typ) // TODO can this stack of conversions be simpler?
		var val any
		valp := (*[2]unsafe.Pointer)(unsafe.Pointer(&val))
		(*valp)[0] = unsafe.Pointer(t)

		name := symName.Name()
		if t.Kind() == abi.Func {
			name = "." + name
		}
		syms[name] = val
	}
	skipHostSharedInits(md)
	return md.pluginpath, syms, md.inittasks, ""
}

// pluginSkipInitPkg reports whether a package's plugin-local init must
// be short-circuited because its data is host-shared. Pairs with the
// linker's peSharedRuntimeData entry for the package's globals.
//
// Implemented as a switch (not a map) so this list adds no package-
// init allocation to the runtime — a runtime-init-time map allocation
// triggers `bad sweepgen in refill` when plugin's runtime evaluates it
// during DLL load before its allocator is fully ready.
//
// Currently testplugin-only. Backlog: have the linker emit a per-
// plugin side-table of skip-init package paths so this list does not
// have to be maintained by hand against peSharedRuntimeData.
func pluginSkipInitPkg(pkg string) bool {
	switch pkg {
	case "testplugin/common":
		return true
	case "runtime":
		// Plugin's runtime package is host-shared via IAT — every
		// scheduler/GC/finalizer global lives in host's instance, not
		// the plugin's. Plugin's runtime init functions would spawn
		// duplicate forcegchelper / sysmon / scavenger goroutines and
		// re-initialise lock state that host already set up; e.g.
		// runtime.init.7 spawns forcegchelper which then throws
		// "forcegc: phase error" because forcegc.idle is already false
		// from host's helper. Skip on Windows where the host-share
		// model applies; on POSIX plugins are independent runtimes
		// and need their own init.
		return GOOS == "windows"
	}
	return false
}

// skipHostSharedInits sets state = 2 (Done) on plugin-local inittasks
// whose init code lives in the host. Three ways an inittask qualifies:
//
//  1. Its first PC resolves to a `.rel` thunk (a 6-byte JMP-via-IAT
//     stub the linker emits for cross-module calls). On Windows v3,
//     every host-shared package's inittask has its first init function
//     pointing at such a thunk because the actual init lives in host.
//     Plugin must NOT re-run host's init — doing so spawns duplicate
//     forcegchelper / sysmon / scavenger goroutines (runtime.init.7
//     specifically), re-acquires already-acquired runtime locks, and
//     races with host's already-initialised state.
//
//  2. On Windows, its first PC does not resolve in any Go module's
//     pclntab (funcname returns ""). With external linking the
//     cross-module stub is the C linker's import thunk, not a `.rel`
//     symbol, so it has no pclntab entry at all. A Go init function
//     always has one, so an unresolvable first PC means the body
//     lives in the host and the task must not re-run
//     (trendvidia/go-archive#61). The linker normally drops such tasks from
//     the plugin's schedule entirely (host-shared `pkg..inittask`
//     converts to an import and inittaskSym skips it), so this
//     branch is defence in depth rather than a path the current
//     linker reaches.
//
//     It has no reachable trigger under the present export policy,
//     and the reason is worth stating because an earlier version of
//     this comment claimed the opposite. Firing needs a task that
//     stayed in the plugin's schedule — its `pkg..inittask` was NOT
//     in the host's export table — whose first init fn WAS exported
//     and converted. peHostExportLess makes that combination
//     impossible: the export cut keeps a prefix of the rank-then-name
//     ordering, `..inittask` ranks 0, and at equal rank `pkg..inittask`
//     sorts before `pkg.init` (`..` precedes `.i`). So a package's
//     task survives the cut whenever any of its init functions does,
//     and an evicted task takes its init bodies with it — the plugin
//     then keeps local bodies and funcname returns a real name.
//     TestPEInittaskOutranksItsInits pins that ordering.
//
//     Keep the branch: on the external-link path the linker's
//     conversion is the only thing dropping the task, and marking a
//     task Done is the safe answer for a PC in no module's pclntab.
//     It is deliberately a silent skip rather than a throw, because
//     the condition is indistinguishable from a genuinely corrupt
//     ftab; narrowing it to a confirmed IAT-thunk range is
//     trendvidia/go#19.
//
//  3. Its package name matches pluginSkipInitPkg's allowlist. Used
//     for cases where the inittask's first PC is plugin-local but
//     the package's data is still host-shared (e.g. testplugin/common
//     where peSharedRuntimeData covers common.X).
//
// On linux/darwin the first PC isn't a thunk (no IAT plumbing), so
// the .rel-suffix and unresolvable-PC branches are no-ops there —
// only the pluginSkipInitPkg allowlist applies.
func skipHostSharedInits(md *moduledata) {
	for _, t := range md.inittasks {
		if t == nil || t.state == 2 || t.nfns == 0 {
			continue
		}
		firstFunc := add(unsafe.Pointer(t), 8)
		f := *(*func())(unsafe.Pointer(&firstFunc))
		fi := findfunc(abi.FuncPCABIInternal(f))
		name := funcname(fi)
		// Windows host-shared init: first PC is in a `.rel` IAT
		// thunk, so the funcname returns ".rel" (no package prefix).
		// These tasks' real bodies are in host; skip.
		if name == ".rel" {
			t.state = 2
			continue
		}
		// External link's cross-module stubs are the C linker's import
		// thunks: no pclntab entry anywhere, funcname is "". Same
		// conclusion — the body is in the host.
		if GOOS == "windows" && name == "" {
			t.state = 2
			continue
		}
		if pluginSkipInitPkg(pkgFromInitName(name)) {
			t.state = 2
		}
	}
}

// pkgFromInitName extracts a package path from an init-function name
// like "testplugin/common.init.0" or "runtime.init". The compiler-
// emitted form is `<pkg>.init` or `<pkg>.init.<n>`. A package path may
// itself contain dots ("gopkg.in/yaml.v2" emits "gopkg.in/yaml.v2.init.0"),
// so the function-name suffix is matched at the END of the symbol and
// stripped, rather than splitting at the first dot after the last '/'.
func pkgFromInitName(name string) string {
	const fn = ".init"
	// Find the last ".init" whose remainder is empty or "." + digits.
	for i := len(name) - len(fn); i >= 0; i-- {
		if name[i:i+len(fn)] != fn {
			continue
		}
		rest := name[i+len(fn):]
		if rest == "" {
			return name[:i]
		}
		if rest[0] != '.' {
			continue
		}
		digits := true
		for j := 1; j < len(rest); j++ {
			if rest[j] < '0' || rest[j] > '9' {
				digits = false
				break
			}
		}
		if digits && len(rest) > 1 {
			return name[:i]
		}
	}
	return name
}

func pluginftabverify(md *moduledata) {
	badtable := false
	for i := 0; i < len(md.ftab); i++ {
		entry := md.textAddr(md.ftab[i].entryoff)
		if md.minpc <= entry && entry <= md.maxpc {
			continue
		}

		f := funcInfo{(*_func)(unsafe.Pointer(&md.pclntable[md.ftab[i].funcoff])), md}
		name := funcname(f)

		// A common bug is f.entry has a relocation to a duplicate
		// function symbol, meaning if we search for its PC we get
		// a valid entry with a name that is useful for debugging.
		name2 := "none"
		entry2 := uintptr(0)
		f2 := findfunc(entry)
		if f2.valid() {
			name2 = funcname(f2)
			entry2 = f2.entry()
		}
		badtable = true
		println("ftab entry", hex(entry), "/", hex(entry2), ": ",
			name, "/", name2, "outside pc range:[", hex(md.minpc), ",", hex(md.maxpc), "], modulename=", md.modulename, ", pluginpath=", md.pluginpath)
	}
	if badtable {
		throw("runtime: plugin has bad symbol table")
	}
}

// inRange reports whether v0 or v1 are in the range [r0, r1].
func inRange(r0, r1, v0, v1 uintptr) bool {
	return (v0 >= r0 && v0 <= r1) || (v1 >= r0 && v1 <= r1)
}

// A ptabEntry is generated by the compiler for each exported function
// and global variable in the main package of a plugin. It is used to
// initialize the plugin module's symbol map.
type ptabEntry struct {
	name nameOff
	typ  typeOff
}

// findPluginModule walks the active modules list, returning the
// moduledata whose pluginpath matches. nil if no match. The caller
// holds canonicalSymsLock; we don't lock here to avoid lock-ordering
// concerns between canonicalSymsLock and modulesSlice's atomicity
// (modulesSlice is read via activeModules without taking a lock —
// it's atomic-store/atomic-load).
//
// The empty pluginpath never matches: the host executable's
// moduledata has pluginpath == "" (only -buildmode=plugin links
// emit go:link.thispluginpath), and selecting the host here would
// let plugin_close mark it bad and empty activeModules(), which
// kills the next GC silently (trendvidia/go-archive#35). Every linkname
// caller — not only package plugin — gets this guard.
func findPluginModule(pluginpath string) *moduledata {
	if pluginpath == "" {
		return nil
	}
	for _, md := range activeModules() {
		if md.pluginpath == pluginpath {
			return md
		}
	}
	return nil
}

//go:linkname plugin_hasDependents plugin.pluginHasDependents
func plugin_hasDependents(pluginpath string) bool {
	lock(&canonicalSymsLock)
	md := findPluginModule(pluginpath)
	r := md != nil && md.refcount > 0
	unlock(&canonicalSymsLock)
	return r
}

//go:linkname plugin_dependents plugin.pluginDependents
func plugin_dependents(pluginpath string) []string {
	lock(&canonicalSymsLock)
	defer unlock(&canonicalSymsLock)
	md := findPluginModule(pluginpath)
	if md == nil || len(md.dependents) == 0 {
		return nil
	}
	out := make([]string, 0, len(md.dependents))
	for dep := range md.dependents {
		// Filter out the host (which has no pluginpath); callers
		// use Dependents() to know which other plugins to Close
		// first, and the host doesn't unload.
		if dep.pluginpath != "" {
			// Copy into host-owned memory. dep.pluginpath's bytes
			// live in the DEPENDENT plugin's RODATA, which that
			// plugin's own Close unmaps — the same hazard
			// plugin.closePlugin clones p.pluginpath for. The
			// caller keeps this slice across exactly that Close
			// (Dependents exists to say which plugins to close
			// first), and its doc promises a stale snapshot, not
			// a fatal one. Allocating under canonicalSymsLock is
			// what this function already does for out itself, and
			// pluginDependentsMsg for its message.
			s, b := rawstring(len(dep.pluginpath))
			copy(b, dep.pluginpath)
			out = append(out, s)
		}
	}
	return out
}

// pluginClosedFuncStub is the target written into every closure
// descriptor's F field at Plugin.Close. A held func value (e.g. one
// returned by plugin.Lookup, or one referenced by a plugin-internal
// global the host obtained through Lookup-of-variable) calls indirect
// through descriptor.F; after the rewrite that indirect lands here
// and panics with a recognisable message.
//
// The rewrite reaches only registered descriptors: static ·f
// descriptors recorded in canonicalSyms, and the per-Lookup heap
// holders threaded through plugin.Plugin.funcDescriptors. A closure
// created at runtime inside the plugin and returned to the host is
// registered nowhere, keeps pointing at the plugin's text, and kills
// the process with an unrecoverable fault when called after Close —
// as does dereferencing a pointer to any of the plugin's variables.
// See plugin.Plugin.Close for the full envelope.
//
// The stub takes no arguments and returns nothing — caller's actual
// signature can be anything. The ABI mismatch is harmless: panic
// unwinds via deferred handlers before the caller's epilogue runs,
// so the caller never observes a return.
//
// Without this rewrite, a held call after dlclose would jump into
// unmapped memory and SIGSEGV; with it, the failure is an ordinary
// (recoverable) Go panic. v2 ships this together with the descriptor-
// writability change in cmd/compile/internal/staticdata.WriteFuncSyms
// — the rewrite at Close requires the target descriptor to live in
// writable .noptrdata rather than RODATA.
func pluginClosedFuncStub() {
	panic(pluginClosedFuncMsg)
}

const pluginClosedFuncMsg = "plugin: function value invoked after Plugin.Close"

// funcSymSuffix is the string a closure-descriptor symbol's name ends
// with: U+00B7 MIDDLE DOT (0xC2 0xB7 in UTF-8) followed by 'f', i.e.
// "·f". cmd/compile/internal/ir.FuncSymName forms descriptor names
// this way and the linker preserves the suffix into the per-module
// funcptrnames blob, where canonicalSyms uses the (suffix-bearing)
// name as its key. Filtering on this suffix at Close distinguishes
// PFUNC slots (descriptor addresses, what we want to rewrite) from
// OCFUNC slots (raw code addresses, irrelevant for stub conversion).
const funcSymSuffix = "·f"

// neutraliseStaticDescriptors rewrites every closure descriptor that
// physically lives in md's writable .noptrdata so its F field points
// at pluginClosedFuncStub. Called from plugin_close before the
// canonicalSyms cleanup tears down the (name, addr, owner) triples.
//
// canonicalSyms is keyed by descriptor name (including the "·f"
// suffix); an entry's addr is the address of the descriptor itself
// (canonicalizeSlots stored *slot, and the slot was initialised by
// SymPtr to a descriptor symbol).
//
// Two filters apply:
//
//   - owner == md: this module was the first walker to register the
//     name. Other modules' walks share this entry by reading addr;
//     a different module's Close handles its own owner=that-module
//     entries. (Heap holders live elsewhere and are processed via
//     plugin_close's funcDescriptors slice, not here.)
//
//   - addr falls within md's own .noptrdata or .data: the rewrite
//     target must physically be ours. The canonical addr can land in
//     another module's address space when ld.so resolved md's slot
//     to a same-named descriptor over there — typically the host's
//     RODATA copy of a stdlib descriptor (e.g. reflect.cvtDirect·f),
//     since the plugin-importing host emits the symbol but, being
//     non-dynlink, lands it read-only. Writing through such an addr
//     SIGSEGVs even though owner==md is true. The descriptor lives
//     in still-mapped memory (host stays loaded) so neutralisation
//     is also unnecessary: a held call lands in code that is not
//     being unmapped by this Close.
//
// Caller holds canonicalSymsLock.
func neutraliseStaticDescriptors(md *moduledata, stubPC uintptr) {
	inMdData := func(addr uintptr) bool {
		if addr >= md.noptrdata && addr < md.enoptrdata {
			return true
		}
		if addr >= md.data && addr < md.edata {
			return true
		}
		return false
	}
	for name, entry := range canonicalSyms {
		if entry.owner != md {
			continue
		}
		if !stringslite.HasSuffix(name, funcSymSuffix) {
			continue
		}
		if !inMdData(entry.addr) {
			continue
		}
		descF := (*uintptr)(unsafe.Pointer(entry.addr))
		*descF = stubPC
	}
}

// goroutineInCode looks for a goroutine that has a stack frame, or
// started, in the code at [lo, hi). It returns the goroutine's ID and
// the name of a function there that it is in, or 0 if there is none.
// The calling goroutine counts.
//
// On linux and darwin a plugin calls its own copy of the runtime, so a
// goroutine blocked in a plugin is in the plugin's gopark, and one the
// plugin created returns to the plugin's goexit even when it runs the
// host's code. Those names say little, so the one reported is that of
// the innermost function there outside package runtime or, failing
// that, of the function the goroutine started in.
//
// The world must be stopped.
func goroutineInCode(lo, hi uintptr) (goid uint64, fn string) {
	assertWorldStopped()

	// On the system stack, every goroutine can be unwound from its saved
	// state, including this one, whose state systemstack saves.
	systemstack(func() {
		var u unwinder
		forEachG(func(gp *g) {
			if goid != 0 {
				return
			}
			switch readgstatus(gp) {
			case _Gidle, _Gdead, _Gdeadextra:
				return
			}
			for u.init(gp, unwindSilentErrors); u.valid(); u.next() {
				if pc := u.frame.pc; pc < lo || pc >= hi {
					continue
				}
				goid = gp.goid
				fn = funcname(u.frame.fn)
				if !stringslite.HasPrefix(fn, "runtime.") {
					return
				}
			}
			if goid != 0 || lo <= gp.startpc && gp.startpc < hi {
				goid = gp.goid
				fn = funcname(findfunc(gp.startpc))
			}
		})
	})
	return goid, fn
}

// The base and size returned describe the address range the module
// occupied — its own text..end bounds, which is not the whole mapping
// (the ELF/Mach-O or PE header sits below text) but is the part a host
// can hold a pointer into. package plugin reserves that range once the
// image is unmapped, so the loader cannot place the NEXT plugin over it
// and a stale pointer faults instead of silently addressing the new
// image (trendvidia/go-archive#122, trendvidia/go-archive#123). They are (0, 0) on any path that
// does not unlink a module, and reading them is only meaningful when
// errstr is "".
//
// Returned from here rather than from a separate hook so the bounds
// are read under the same lock acquisition that unlinks the module —
// there is no window in which the two could disagree — and so the set
// of runtime symbols pushed into package plugin's namespace does not
// grow (pinned by TestRuntimePushesIntoPluginNamespace, and open on
// trendvidia/go-archive#86).
//
//go:linkname plugin_close plugin.pluginClose
func plugin_close(pluginpath string, heapDescriptors []*uintptr) (errstr string, base, size uintptr) {
	if pluginpath == "" {
		// Belt and braces with findPluginModule: "" names the host
		// executable's moduledata, which must never be closed
		// (trendvidia/go-archive#35).
		return "empty pluginpath names the host program, not a plugin", 0, 0
	}
	// The check for goroutines in the plugin and the teardown share one
	// stop: a goroutine that calls a Lookup result afterwards finds the
	// panic stub, so none can enter the plugin once the check passes.
	//
	// A goroutine whose last act in the plugin was to tell the host that
	// it is done may still be on its way out, so look again for a while
	// before refusing. Without that, a host that waited for a plugin's
	// goroutines on a channel was refused in 146 of 1000 closes.
	const maxWait = 100 * 1000 * 1000 // 100ms, in total
	for wait, waited := int64(10*1000), int64(0); ; wait *= 2 {
		stw := stopTheWorld(stwPluginClose)
		var busy bool
		errstr, busy, base, size = closePluginModule(pluginpath, heapDescriptors)
		startTheWorld(stw)
		if !busy || waited >= maxWait {
			return errstr, base, size
		}
		wait = min(wait, maxWait-waited)
		timeSleep(wait)
		waited += wait
	}
}

// closePluginModule is plugin_close's work. It reports busy, with an
// errstr, if a goroutine is in the plugin. The world must be stopped.
func closePluginModule(pluginpath string, heapDescriptors []*uintptr) (errstr string, busy bool, base, size uintptr) {
	assertWorldStopped()

	lock(&canonicalSymsLock)
	defer unlock(&canonicalSymsLock)

	md := findPluginModule(pluginpath)
	if md == nil {
		return "plugin not found: " + pluginpath, false, 0, 0
	}
	if md.refcount > 0 {
		return pluginDependentsMsg(md), false, 0, 0
	}
	if goid, fn := goroutineInCode(md.text, md.etext); goid != 0 {
		var buf [20]byte
		return "goroutine " + string(itoa(buf[:], goid)) + " is still in the plugin, in " + fn, true, 0, 0
	}

	// Capture the module's extent before the teardown below unlinks
	// it; package plugin reserves this range after the image is
	// unmapped (trendvidia/go-archive#122, trendvidia/go-archive#123).
	if md.end > md.text {
		base, size = md.text, md.end-md.text
	}

	// Convert every reachable held descriptor pointing into this
	// module to a panic-on-call. Two distinct sources:
	//
	//   (1) Static closure descriptors emitted by the compiler for
	//       the plugin's own PFUNC values. Reachable from anything
	//       (host or other plugin) that holds a function-typed
	//       variable whose address ultimately resolves into this
	//       module's data — e.g. the host obtained `*[]func()` via
	//       Lookup-of-variable. Rewritten via canonicalSyms walk.
	//
	//   (2) Heap descriptors allocated per call by plugin.Lookup
	//       when the user requested a function symbol — each such
	//       Lookup escapes a 1-word holder containing the dlsym'd
	//       code address; the func value's data pointer points at
	//       that holder, not at the static descriptor. The plugin
	//       package threads the slice of holders to us.
	//
	// Closures created at runtime inside the plugin and returned to
	// the host are reachable from neither source; their calls after
	// Close fault fatally. See pluginClosedFuncStub's doc comment.
	//
	// Both rewrites must happen BEFORE dlclose (added in the second
	// half of v2): once the plugin's text and data are unmapped we
	// can neither read the descriptor's current contents nor write
	// new ones without faulting.
	stubPC := abi.FuncPCABIInternal(pluginClosedFuncStub)
	neutraliseStaticDescriptors(md, stubPC)
	for _, descF := range heapDescriptors {
		if descF != nil {
			*descF = stubPC
		}
	}

	// Remove canonicalSyms entries owned by this module — they
	// referenced this module's now-disappearing addresses.
	for name, entry := range canonicalSyms {
		if entry.owner == md {
			delete(canonicalSyms, name)
		}
	}

	// Remove pkgOwners entries naming this module as owner — peers
	// loaded after this point that import the same package will see
	// no owner and become canonical themselves.
	for k, owner := range pkgOwners {
		if owner == md {
			delete(pkgOwners, k)
		}
	}

	// Decrement refcount on every module THIS one was depending on.
	// We didn't track outbound edges directly; iterate to find them.
	for _, other := range activeModules() {
		if other == md {
			continue
		}
		if _, ok := other.dependents[md]; ok {
			delete(other.dependents, md)
			other.refcount--
		}
	}

	// Drop the closing module's own dependents map (if any) from the
	// GC anchor slice — this module won't appear as a target again,
	// so the map is no longer needed. Compacting in-place keeps the
	// slice O(N). Maps are not directly comparable, so we compare the
	// underlying *Map header via unsafe.Pointer.
	if md.dependents != nil {
		closing := *(*unsafe.Pointer)(unsafe.Pointer(&md.dependents))
		w := dependentsRoots[:0]
		for _, m := range dependentsRoots {
			if *(*unsafe.Pointer)(unsafe.Pointer(&m)) != closing {
				w = append(w, m)
			}
		}
		dependentsRoots = w
		md.dependents = nil
	}

	// Drop this module's itabs from the global itab table. They are
	// not reachable through any plugin API, but find() dereferences
	// every non-nil entry it probes, so leaving them makes an
	// unrelated interface lookup anywhere in the process fault once
	// the image is unmapped (trendvidia/go-archive#150). Nothing else removes
	// them: upstream never unloads a module, so addModuleItabs only
	// ever grows the table.
	//
	// Done before the chain unlink so md.types/itaboffset/itabsize are
	// still the module's own, and before Plugin.Close's
	// syncBeforeUnmap, whose stop-the-world is what orders this against
	// the unmap that follows.
	lock(&itabLock)
	itabsPurgeModule(md)
	unlock(&itabLock)

	// Mark the module bad so it won't appear in subsequent
	// modulesinit results, and unlink it from the firstmoduledata
	// chain so the chain walker skips it. We don't dlclose the .so
	// in v1; the OS keeps the mapping but no Go state references it.
	md.bad = true
	detachModule(md)
	// Rebuild activeModules so the unlinked module disappears from
	// future iterations.
	modulesinit()
	return "", false, base, size
}

// detachModule unlinks md from the firstmoduledata chain. Shared by
// plugin_close and plugin_validatePkghashes (the Windows
// pkghash-mismatch path), which must both remove a module before its
// backing image can go away. The post-load ABI rejection
// (plugin_rejectChainedModule) does not use it: that path must not
// dereference the rejected module at all, so it truncates the chain at
// the caller's pre-load tail instead.
//
// If md is the chain tail, addmoduledata's append cursor still points
// at it; retreat the cursor to the new tail. Without this, the next
// module load stores through lastmoduledatap into the closed plugin's
// (about to be unmapped) image — faulting where the OS unmaps eagerly
// (darwin dlopen, windows addmoduledata) — or, where the mapping
// lingers (glibc), silently links the new module onto the detached
// node, leaving it unreachable from firstmoduledata and surfacing as
// "plugin already loaded". See issue trendvidia/go-archive#5.
//
// Callers hold pluginsMu (via closePlugin / open), which serialises
// chain mutation against concurrent loads.
func detachModule(md *moduledata) {
	for prev := &firstmoduledata; prev.next != nil; prev = prev.next {
		if prev.next == md {
			prev.next = md.next
			if lastmoduledatap == md {
				lastmoduledatap = prev
			}
			break
		}
	}
}

// plugin_chainTail reports the address of the last moduledata on the
// chain. plugin.Open on Windows snapshots it before LoadLibrary and
// compares after: addmoduledata (run from the plugin's DllMain inside
// LoadLibrary) appends exactly one node, so an unchanged tail means the
// DLL never registered in THIS process — typically because it was
// linked against another program's import library and PE bound its
// imports by module name elsewhere. The caller must refuse such a load
// instead of validating: plugin_validatePkghashes takes the last
// non-bad module as the just-loaded candidate, and on a chain that did
// not grow that is a healthy earlier plugin — the peer scan would
// exclude the true owner, silently passing a divergent build, or a
// host-carrier mismatch would mark and detach the WRONG moduledata
// while the offender's image is unmapped. Observed in CI while building
// the trendvidia/go-archive#24 peer-lock fixture (trendvidia/go-archive#31).
//
// Caller holds pluginsMu (as open does), which serialises chain
// mutation against concurrent loads and closes.
//
//go:linkname plugin_chainTail plugin.chainTail
func plugin_chainTail() uintptr {
	tail := &firstmoduledata
	for tail.next != nil {
		tail = tail.next
	}
	return uintptr(unsafe.Pointer(tail))
}

// pluginDependentsMsg formats the Close-refusal error. It names each
// dependent pluginpath so the caller can act on the refusal without a
// separate Plugin.Dependents round-trip (trendvidia/go-archive#26).
//
// Keys with an empty pluginpath would be host-class edges. No code
// path records one today — recordDependency's referencer is always a
// loading plugin, and the host registers nothing — but if one ever
// did, name it here rather than silently omitting it from the reason
// while still refusing the Close.
func pluginDependentsMsg(md *moduledata) string {
	host := false
	for dep := range md.dependents {
		if dep.pluginpath == "" {
			host = true
		}
	}
	msg := "plugin has dependents; Close them first:"
	first := true
	// Walk activeModules rather than the map so names come out in
	// load order instead of map iteration order.
	for _, dep := range activeModules() {
		if dep.pluginpath == "" {
			continue
		}
		if _, ok := md.dependents[dep]; !ok {
			continue
		}
		if !first {
			msg += ","
		}
		first = false
		msg += " " + dep.pluginpath
	}
	if host {
		msg += "; the host program also holds references into it"
	}
	return msg
}

// plugin_syncBeforeUnmap is a stop-the-world barrier the plugin package
// takes AFTER plugin_close has unlinked a closed plugin's moduledata
// (its modulesinit above drops the module from activeModules) and
// BEFORE the plugin's image is unmapped by dlclose/FreeLibrary.
//
// The GC scans every active module's data/bss roots in runtime.markroot
// by ranging over activeModules(). A mark worker that loaded the module
// slice before plugin_close's modulesinit() can still be mid-scan of the
// closing plugin's data when the unmap frees those pages, faulting
// (observed as an access violation in markroot during Plugin.Close on
// windows/amd64, timing-dependent). Stopping and restarting the world
// forces every P past a safe point, so no worker retains the pre-unlink
// slice; after startTheWorld, markroot reloads activeModules() (the
// closed module now absent) and the subsequent unmap touches no memory
// the GC will scan.
//
//go:linkname plugin_syncBeforeUnmap plugin.syncBeforeUnmap
func plugin_syncBeforeUnmap() {
	stw := stopTheWorld(stwPluginClose)
	startTheWorld(stw)
}
