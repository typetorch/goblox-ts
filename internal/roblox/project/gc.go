package project

import (
	"os"
	"runtime/debug"
)

// gcPercent is goblox's GOGC. Keep it at Go's default 100 so dead checker/transform allocations are
// reclaimed promptly instead of ballooning peak RSS on memory-constrained machines.
const gcPercent = 100

// lowMemoryGCPercent is the GOGC of --lowMemory / GOBLOX_LOW_MEMORY=1: the heap may grow to 1.5x what the
// last GC left alive, so peak memory follows the project's live heap.
const lowMemoryGCPercent = 50

// lowMemory is whether TuneLowMemoryGC ran: SetBuildGC then keeps lowMemoryGCPercent in watch mode.
var lowMemory bool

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

// TuneLowMemoryGC sets lowMemoryGCPercent for --lowMemory / GOBLOX_LOW_MEMORY=1 builds, unless the caller
// set GOGC or GOMEMLIMIT. It sets no fixed memory limit: peak memory scales with the project (about 270 MB
// for a 400-file game, 1.3 GB for 4,000 files). A fixed limit below the live heap made the GC run back to
// back (4,000 files: 93 s and 798 CPU-s instead of 24 s and 51 CPU-s). TuneGC's limit, where it sets one,
// stays.
func TuneLowMemoryGC() {
	if gcFromEnvironment() {
		return
	}
	lowMemory = true
	debug.SetGCPercent(lowMemoryGCPercent)
}

// idleGCPercent is the GOGC of a watcher between builds: Go's default. The polls make a little garbage
// all the time, which at gcPercent would pile up for a long time on top of the session's state.
const idleGCPercent = 100

// SetBuildGC switches between gcPercent, while a watch build runs, and idleGCPercent between builds. After
// TuneLowMemoryGC it keeps lowMemoryGCPercent in both. GOGC or GOMEMLIMIT in the environment leave Go's own
// settings alone, as in TuneGC.
func SetBuildGC(building bool) {
	if gcFromEnvironment() {
		return
	}
	switch {
	case lowMemory:
		debug.SetGCPercent(lowMemoryGCPercent)
	case building:
		debug.SetGCPercent(gcPercent)
	default:
		debug.SetGCPercent(idleGCPercent)
	}
}

func gcFromEnvironment() bool {
	return os.Getenv("GOGC") != "" || os.Getenv("GOMEMLIMIT") != ""
}
