// Package readahead lists folders ahead of a depth-first walk, in parallel. A walk that asks for one folder
// at a time waits for every listing in turn; on a slow disk that wait is most of a build. Here each listing
// queues the listings of its subfolders, which a few workers read while the walk is busy elsewhere. The walk
// itself keeps its order, so it reports the same results and the same first error as a walk without read-ahead.
//
// A read-ahead lives for one walk: Close it when the walk is done. Nothing is kept for a later walk, so a
// folder changed between two walks is always listed again.
package readahead

import (
	"runtime"
	"slices"
	"sync"
)

// Workers is how many listings are read at once, at most. Listing waits on the disk, not the CPU, so it
// goes beyond the number of CPUs; it stays small enough to keep open handles and memory bounded.
func Workers() int {
	return min(32, max(8, 4*runtime.GOMAXPROCS(0)))
}

const (
	queued = iota
	running
	done
)

type listing[T any] struct {
	path   string
	state  int
	ready  chan struct{}
	result T
}

// lister is the shared mechanism: list reads one folder, children names the subfolders of a listing to
// read ahead (nil to stop there).
type lister[T any] struct {
	list     func(path string) T
	children func(path string, result T) []string

	mu       sync.Mutex
	listings map[string]*listing[T]
	// stack holds the queued listings; the last pushed is read first, so the workers follow a depth-first walk
	stack   []*listing[T]
	workers int
	max     int
	closed  bool
	wg      sync.WaitGroup
}

func newLister[T any](list func(path string) T, children func(path string, result T) []string) *lister[T] {
	return &lister[T]{list: list, children: children, listings: map[string]*listing[T]{}, max: Workers()}
}

// get returns the listing of path: read ahead, or read now when no worker has started on it.
func (l *lister[T]) get(path string) T {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return l.list(path)
	}
	entry := l.listings[path]
	if entry == nil {
		entry = &listing[T]{path: path, ready: make(chan struct{})}
		l.listings[path] = entry
	}
	if entry.state == queued {
		// the walk needs it now: read it here rather than wait for its turn in the queue
		entry.state = running
		l.mu.Unlock()
		l.finish(entry, l.list(path))
		return entry.result
	}
	l.mu.Unlock()
	<-entry.ready
	return entry.result
}

// peek returns the listing of path when it was read or is being read, without starting one.
func (l *lister[T]) peek(path string) (T, bool) {
	l.mu.Lock()
	entry := l.listings[path]
	if l.closed || entry == nil || entry.state == queued {
		l.mu.Unlock()
		var zero T
		return zero, false
	}
	l.mu.Unlock()
	<-entry.ready
	return entry.result, true
}

func (l *lister[T]) finish(entry *listing[T], result T) {
	entry.result = result
	var children []string
	if l.children != nil {
		children = l.children(entry.path, result)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	entry.state = done
	close(entry.ready)
	if l.closed {
		return
	}
	// pushed in reverse, so the first subfolder is read first
	for _, child := range slices.Backward(children) {
		if l.listings[child] != nil {
			continue
		}
		queuedEntry := &listing[T]{path: child, ready: make(chan struct{})}
		l.listings[child] = queuedEntry
		l.stack = append(l.stack, queuedEntry)
	}
	for l.workers < l.max && l.workers < len(l.stack) {
		l.workers++
		l.wg.Add(1)
		go l.work()
	}
}

func (l *lister[T]) work() {
	defer l.wg.Done()
	for {
		l.mu.Lock()
		var entry *listing[T]
		for len(l.stack) > 0 && !l.closed {
			last := l.stack[len(l.stack)-1]
			l.stack[len(l.stack)-1] = nil
			l.stack = l.stack[:len(l.stack)-1]
			if last.state == queued {
				entry = last
				break
			}
		}
		if entry == nil {
			l.workers--
			l.mu.Unlock()
			return
		}
		entry.state = running
		l.mu.Unlock()
		l.finish(entry, l.list(entry.path))
	}
}

// close stops the read-ahead, waits for the listings being read and forgets them all.
func (l *lister[T]) close() {
	l.mu.Lock()
	l.closed = true
	clear(l.stack)
	l.stack = nil
	l.mu.Unlock()
	l.wg.Wait()
	l.mu.Lock()
	// listings someone already waits on are done or running, so dropping the map strands no one
	l.listings = map[string]*listing[T]{}
	l.mu.Unlock()
}
