package watcher

import (
	"sync"
	"time"
)

// Debouncer coalesces rapid filesystem events for the same file path.
// After the cooldown expires without further events for that path,
// the callback fires. This prevents processing files that are still
// being written to disk.
type Debouncer struct {
	mu       sync.Mutex
	timers   map[string]*time.Timer
	cooldown time.Duration
	closed   bool
	running  sync.WaitGroup
}

// NewDebouncer creates a Debouncer with the given cooldown duration.
func NewDebouncer(cooldown time.Duration) *Debouncer {
	return &Debouncer{
		timers:   make(map[string]*time.Timer),
		cooldown: cooldown,
	}
}

// Debounce schedules fn to be called after the cooldown period.
// If Debounce is called again for the same key before the cooldown
// expires, the timer is reset. This prevents processing files that
// are still being written.
func (d *Debouncer) Debounce(key string, fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return
	}
	if timer, found := d.timers[key]; found {
		timer.Stop()
	}

	var timer *time.Timer
	timer = time.AfterFunc(d.cooldown, func() {
		d.mu.Lock()
		if d.timers[key] != timer { // reset or cancelled as it fired
			d.mu.Unlock()
			return
		}
		delete(d.timers, key)
		d.running.Add(1)
		d.mu.Unlock()

		defer d.running.Done()
		fn()
	})
	d.timers[key] = timer
}

// Pending reports whether a callback for key is waiting for its cooldown.
func (d *Debouncer) Pending(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, found := d.timers[key]
	return found
}

// Cancel cancels the pending timer for the given key, if any.
func (d *Debouncer) Cancel(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if timer, found := d.timers[key]; found {
		timer.Stop()
		delete(d.timers, key)
	}
}

// CancelAll cancels all pending timers and waits for callbacks that are
// already running. Nothing fires after it returns. Used during shutdown.
func (d *Debouncer) CancelAll() {
	d.mu.Lock()
	d.closed = true
	for key, timer := range d.timers {
		timer.Stop()
		delete(d.timers, key)
	}
	d.mu.Unlock()

	d.running.Wait()
}
