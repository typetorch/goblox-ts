package project

import (
	"math"
	"runtime/debug"
	"testing"
)

// gcState reads the current GOGC and memory limit without changing them.
func gcState() (percent int, limit int64) {
	percent = debug.SetGCPercent(-1)
	debug.SetGCPercent(percent)
	return percent, debug.SetMemoryLimit(-1)
}

func restoreGC(t *testing.T) {
	percent, limit := gcState()
	low := lowMemory
	t.Cleanup(func() {
		debug.SetGCPercent(percent)
		debug.SetMemoryLimit(limit)
		lowMemory = low
	})
}

func TestTuneLowMemoryGCSetsNoFixedLimit(t *testing.T) {
	restoreGC(t)
	t.Setenv("GOGC", "")
	t.Setenv("GOMEMLIMIT", "")
	lowMemory = false
	debug.SetMemoryLimit(math.MaxInt64)
	TuneLowMemoryGC()
	if percent, limit := gcState(); percent != lowMemoryGCPercent || limit != math.MaxInt64 {
		t.Fatalf("after TuneLowMemoryGC: GOGC %d, limit %d; want %d and no limit", percent, limit, lowMemoryGCPercent)
	}
	// a --lowMemory watcher keeps GOGC 50 during and between builds
	for _, building := range []bool{true, false} {
		SetBuildGC(building)
		if percent, limit := gcState(); percent != lowMemoryGCPercent || limit != math.MaxInt64 {
			t.Fatalf("SetBuildGC(%v) after TuneLowMemoryGC: GOGC %d, limit %d", building, percent, limit)
		}
	}
}

func TestSetBuildGCDefault(t *testing.T) {
	restoreGC(t)
	t.Setenv("GOGC", "")
	t.Setenv("GOMEMLIMIT", "")
	lowMemory = false
	SetBuildGC(true)
	if percent, _ := gcState(); percent != gcPercent {
		t.Fatalf("building: GOGC %d, want %d", percent, gcPercent)
	}
	SetBuildGC(false)
	if percent, _ := gcState(); percent != idleGCPercent {
		t.Fatalf("idle: GOGC %d, want %d", percent, idleGCPercent)
	}
}

func TestGCEnvironmentWins(t *testing.T) {
	for _, env := range []struct{ name, value string }{{"GOGC", "77"}, {"GOMEMLIMIT", "2GiB"}} {
		t.Run(env.name, func(t *testing.T) {
			restoreGC(t)
			t.Setenv("GOGC", "")
			t.Setenv("GOMEMLIMIT", "")
			t.Setenv(env.name, env.value)
			lowMemory = false
			debug.SetGCPercent(77)
			debug.SetMemoryLimit(3 << 30)
			TuneLowMemoryGC()
			SetBuildGC(true)
			SetBuildGC(false)
			TuneGC()
			if percent, limit := gcState(); percent != 77 || limit != 3<<30 || lowMemory {
				t.Fatalf("with %s set: GOGC %d, limit %d, lowMemory %v; want them untouched", env.name, percent, limit, lowMemory)
			}
		})
	}
}
