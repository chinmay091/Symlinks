package pipeline

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"symlinks/internal/models"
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

		if !m.matches(event) {
			continue
		}

		m.logger.Printf("MATCH: '%s' passed all criteria", event.FileName)
		m.out <- event
	}
}

// matches checks if the event passes all configured match criteria.
// All non-zero criteria must pass (AND logic).
func (m *Matcher) matches(event models.FileEvent) bool {
	rule := event.Rule
	mc := rule.Match

	// If no rich match config, the watcher already filtered by extension
	if mc == nil {
		return true
	}

	// Extension check (overrides AllowedExtensions if set in MatchConfig)
	if len(mc.Extensions) > 0 {
		ext := strings.ToLower(filepath.Ext(event.FileName))
		found := false
		for _, allowed := range mc.Extensions {
			if ext == strings.ToLower(allowed) {
				found = true
				break
			}
		}
		if !found {
			m.logger.Printf("MATCH: skip '%s': ext '%s' not in %v", event.FileName, ext, mc.Extensions)
			return false
		}
	}

	// Glob pattern
	if mc.Pattern != "" {
		matched, err := filepath.Match(mc.Pattern, event.FileName)
		if err != nil {
			m.logger.Printf("MATCH: skip '%s': bad glob pattern '%s': %v", event.FileName, mc.Pattern, err)
			return false
		}
		if !matched {
			m.logger.Printf("MATCH: skip '%s': glob '%s' didn't match", event.FileName, mc.Pattern)
			return false
		}
	}

	// Regex pattern
	if mc.Regex != "" {
		matched, err := regexp.MatchString(mc.Regex, event.FileName)
		if err != nil {
			m.logger.Printf("MATCH: skip '%s': bad regex '%s': %v", event.FileName, mc.Regex, err)
			return false
		}
		if !matched {
			m.logger.Printf("MATCH: skip '%s': regex '%s' didn't match", event.FileName, mc.Regex)
			return false
		}
	}

	// Minimum file size
	if mc.MinSizeBytes > 0 && event.FileSize < mc.MinSizeBytes {
		m.logger.Printf("MATCH: skip '%s': size %d < min %d", event.FileName, event.FileSize, mc.MinSizeBytes)
		return false
	}

	// Maximum file size
	if mc.MaxSizeBytes > 0 && event.FileSize > mc.MaxSizeBytes {
		m.logger.Printf("MATCH: skip '%s': size %d > max %d", event.FileName, event.FileSize, mc.MaxSizeBytes)
		return false
	}

	// File age (must be older than N minutes)
	if mc.OlderThanMinutes > 0 {
		age := time.Since(event.FileModTime)
		required := time.Duration(mc.OlderThanMinutes) * time.Minute
		if age < required {
			m.logger.Printf("MATCH: skip '%s': age %s < required %s", event.FileName, age.Round(time.Second), required)
			return false
		}
	}

	return true
}
