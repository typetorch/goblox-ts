package project

import (
	"os"
	"runtime/debug"
)

// gcPercent is goblox's GOGC. Keep it at Go's default 100 so dead checker/transform allocations are
// reclaimed promptly instead of ballooning peak RSS on memory-constrained machines.
const gcPercent = 100

// TuneGC sets gcPercent and a soft memory limit of a third of the physical memory (at least 1 GiB), so the
// GC collects sooner on a machine that has little. GOGC or GOMEMLIMIT in the environment leave Go's own
// settings alone.
func TuneGC() {
	if gcFromEnvironment() {
		return
	}
	debug.SetGCPercent(gcPercent)
	if total := physicalMemory(); total > 0 {
		debug.SetMemoryLimit(int64(max(total/3, 1<<30)))
	}
}

// TuneLowMemoryGC configures tighter GC settings for --lowMemory / GOBLOX_LOW_MEMORY=1 builds
// targeting < 400 MB peak RSS without GC thrashing, unless the caller explicitly set GOGC or GOMEMLIMIT.
func TuneLowMemoryGC() {
	if gcFromEnvironment() {
		return
	}
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(385 << 20)
}

// idleGCPercent is the GOGC of a watcher between builds: Go's default. The polls make a little garbage
// all the time, which at gcPercent would pile up for a long time on top of the session's state.
const idleGCPercent = 100

// SetBuildGC switches between gcPercent, while a watch build runs, and idleGCPercent between builds. GOGC
// or GOMEMLIMIT in the environment leave Go's own settings alone, as in TuneGC.
func SetBuildGC(building bool) {
	if gcFromEnvironment() {
		return
	}
	if building {
		debug.SetGCPercent(gcPercent)
	} else {
		debug.SetGCPercent(idleGCPercent)
	}
}

func gcFromEnvironment() bool {
	return os.Getenv("GOGC") != "" || os.Getenv("GOMEMLIMIT") != ""
}
