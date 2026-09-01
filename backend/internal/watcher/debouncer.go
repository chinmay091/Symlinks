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

	if timer, found := d.timers[key]; found {
		timer.Reset(d.cooldown)
		return
	}

	d.timers[key] = time.AfterFunc(d.cooldown, func() {
		fn()
		d.mu.Lock()
		delete(d.timers, key)
		d.mu.Unlock()
	})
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

// CancelAll cancels all pending timers. Used during shutdown.
func (d *Debouncer) CancelAll() {
	d.mu.Lock()
	defer d.mu.Unlock()

	for key, timer := range d.timers {
		timer.Stop()
		delete(d.timers, key)
	}
}
