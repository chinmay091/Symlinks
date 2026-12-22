package pipeline

import (
	"context"
	"fmt"
	"log"
	"time"

	"symlinks/internal/models"
	"symlinks/internal/store"
)

// ResultHandler is called for each pipeline result. External systems
// (API server, SQLite store, desktop notifier) register handlers here.
type ResultHandler func(result models.Result)

// Pipeline orchestrates the multi-stage event processing pipeline.
// Events flow through: Matcher → Transformer → Executor → Notifier.
// Each stage runs in its own goroutine, connected by channels.
type Pipeline struct {
	matcher     *Matcher
	transformer *Transformer
	executor    *Executor
	results     <-chan models.Result
	logger      *log.Logger
	done        chan struct{} // signals when all stages have exited
	handlers    []ResultHandler
}

// New creates a Pipeline that reads FileEvents from the input channel.
// dryRun controls whether the executor actually performs file operations.
// ledger keeps files that stay in their source from being handled twice.
func New(in <-chan models.FileEvent, dryRun bool, ledger *store.Ledger, logger *log.Logger) *Pipeline {
	bufSize := 32

	// Wrap input channel to inject dry-run flag
	wrappedIn := in
	if dryRun {
		ch := make(chan models.FileEvent, bufSize)
		go func() {
			defer close(ch)
			for event := range in {
				event.DryRun = true
				ch <- event
			}
		}()
		wrappedIn = ch
	}

	matcher := NewMatcher(wrappedIn, bufSize, logger)
	transformer := NewTransformer(matcher.Out(), bufSize, logger)
	executor := NewExecutor(transformer.Out(), bufSize, ledger, logger)

	return &Pipeline{
		matcher:     matcher,
		transformer: transformer,
		executor:    executor,
		results:     executor.Out(),
		logger:      logger,
		done:        make(chan struct{}),
	}
}

// OnResult registers a handler that is called for every pipeline result.
// Must be called before Start.
func (p *Pipeline) OnResult(handler ResultHandler) {
	p.handlers = append(p.handlers, handler)
}

// Start launches all pipeline stages as goroutines and runs the
// notifier (final stage) in the background. Call Drain to wait
// for all stages to finish after the input channel is closed.
func (p *Pipeline) Start(ctx context.Context) {
	// Stage 1: Matcher
	go p.matcher.Run()

	// Stage 2: Transformer
	go p.transformer.Run()

	// Stage 3: Executor
	go p.executor.Run()

	// Stage 4: Notifier (log results + invoke handlers)
	go p.notifyLoop(ctx)

	p.logger.Println("pipeline started (match → transform → execute → notify)")
}

// Drain waits for all pipeline stages to complete. Call this after
// the input channel has been closed (e.g., after watcher stops).
func (p *Pipeline) Drain(ctx context.Context) {
	select {
	case <-p.done:
		p.logger.Println("pipeline drained")
	case <-ctx.Done():
		p.logger.Println("pipeline drain timed out")
	}
}

// notifyLoop is the final pipeline stage. It reads results, logs them,
// and invokes all registered result handlers (API server, SQLite store,
// desktop notifier).
func (p *Pipeline) notifyLoop(ctx context.Context) {
	defer close(p.done)

	var processed, errors, skipped int

	for result := range p.results {
		// Invoke registered handlers
		for _, handler := range p.handlers {
			handler(result)
		}

		// Log the result
		switch {
		case result.Error != nil:
			errors++
			p.logger.Printf("NOTIFY: ❌ %s — %v", result.Event.FileName, result.Error)

		case result.Method == "skip":
			skipped++
			p.logger.Printf("NOTIFY: ⏭ %s — skipped (%s)", result.Event.FileName, result.Conflict)

		case result.Method == "dry_run":
			processed++
			p.logger.Printf("NOTIFY: 🔍 %s — dry run [%s]",
				result.Event.FileName, result.Action)

		default:
			processed++
			msg := fmt.Sprintf("NOTIFY: ✅ %s — %s [%s, %s]",
				result.Event.FileName, result.Action,
				result.Method, result.Duration.Round(time.Millisecond))
			if result.Conflict != "" {
				msg += fmt.Sprintf(" (conflict: %s)", result.Conflict)
			}
			p.logger.Println(msg)
		}
	}

	p.logger.Printf("pipeline summary: processed=%d errors=%d skipped=%d", processed, errors, skipped)
}
