package pipeline

import (
	"log"
	"os"

	"symlinks/internal/models"
	"symlinks/internal/rules"
)

// Matcher is the first pipeline stage. It receives raw file events
// and filters them against the rule's rich matching criteria.
// Events that pass all criteria are forwarded to the output channel.
type Matcher struct {
	in     <-chan models.FileEvent
	out    chan models.FileEvent
	logger *log.Logger
}

// NewMatcher creates a Matcher that reads from in and writes matches to out.
func NewMatcher(in <-chan models.FileEvent, bufSize int, logger *log.Logger) *Matcher {
	return &Matcher{
		in:     in,
		out:    make(chan models.FileEvent, bufSize),
		logger: logger,
	}
}

// Out returns the output channel for the next pipeline stage.
func (m *Matcher) Out() <-chan models.FileEvent {
	return m.out
}

// Run processes events until the input channel is closed.
// It enriches each event with file metadata (size, mod time)
// and applies the rule's match criteria.
func (m *Matcher) Run() {
	defer close(m.out)

	for event := range m.in {
		// Enrich with file metadata
		info, err := os.Stat(event.SourcePath)
		if err != nil {
			m.logger.Printf("MATCH: skip '%s': %v", event.FileName, err)
			continue
		}
		event.FileSize = info.Size()
		event.FileModTime = info.ModTime()

		if reason := rules.Reject(event.Rule, event.FileName, event.FileSize, event.FileModTime); reason != "" {
			m.logger.Printf("MATCH: skip '%s': %s", event.FileName, reason)
			continue
		}

		m.logger.Printf("MATCH: '%s' passed all criteria", event.FileName)
		m.out <- event
	}
}
