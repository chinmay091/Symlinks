package pipeline

import (
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"symlinks/internal/models"
)

// Transformer is the second pipeline stage. It determines the
// final destination path by applying rename templates and resolving
// the action chain from the rule.
type Transformer struct {
	in     <-chan models.FileEvent
	out    chan models.FileEvent
	logger *log.Logger
}

// NewTransformer creates a Transformer reading from in.
func NewTransformer(in <-chan models.FileEvent, bufSize int, logger *log.Logger) *Transformer {
	return &Transformer{
		in:     in,
		out:    make(chan models.FileEvent, bufSize),
		logger: logger,
	}
}

// Out returns the output channel for the next pipeline stage.
func (t *Transformer) Out() <-chan models.FileEvent {
	return t.out
}

// Run processes events until the input channel is closed.
// It applies rename templates and resolves destination paths.
func (t *Transformer) Run() {
	defer close(t.out)

	for event := range t.in {
		event = t.transform(event)
		t.out <- event
	}
}

// transform applies rename templates and resolves the final destination.
func (t *Transformer) transform(event models.FileEvent) models.FileEvent {
	actions := event.Rule.EffectiveActions()

	for _, action := range actions {
		switch action.Type {
		case models.ActionRename:
			if action.Template != "" {
				newName := applyTemplate(action.Template, event)
				event.FileName = newName
				event.DestPath = filepath.Join(filepath.Dir(event.DestPath), newName)
				t.logger.Printf("TRANSFORM: renamed to '%s'", newName)
			}

		case models.ActionMove, models.ActionCopy:
			// Override destination if action specifies one
			if action.Destination != "" {
				event.DestPath = filepath.Join(action.Destination, event.FileName)
			}
		}
	}

	t.logger.Printf("TRANSFORM: '%s' -> '%s'", event.SourcePath, event.DestPath)
	return event
}

// applyTemplate replaces template placeholders with actual values.
// Supported placeholders:
//
//	{name}     - file name without extension
//	{ext}      - file extension including dot
//	{date}     - current date as YYYY-MM-DD
//	{time}     - current time as HH-MM-SS
//	{datetime} - current datetime as YYYY-MM-DD_HH-MM-SS
//	{year}     - current year
//	{month}    - current month (01-12)
//	{day}      - current day (01-31)
//	{size}     - file size in bytes
func applyTemplate(tmpl string, event models.FileEvent) string {
	ext := filepath.Ext(event.FileName)
	name := strings.TrimSuffix(event.FileName, ext)
	now := time.Now()

	replacer := strings.NewReplacer(
		"{name}", name,
		"{ext}", ext,
		"{date}", now.Format("2006-01-02"),
		"{time}", now.Format("15-04-05"),
		"{datetime}", now.Format("2006-01-02_15-04-05"),
		"{year}", now.Format("2006"),
		"{month}", now.Format("01"),
		"{day}", now.Format("02"),
		"{size}", fmt.Sprintf("%d", event.FileSize),
	)

	return replacer.Replace(tmpl)
}
