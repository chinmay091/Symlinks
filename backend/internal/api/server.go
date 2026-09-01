package api

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"symlinks/internal/dashboard"
	"symlinks/internal/models"
	"symlinks/internal/store"
)

// Stats tracks daemon-wide metrics, safe for concurrent access.
type Stats struct {
	StartTime      time.Time
	FilesProcessed atomic.Int64
	FilesFailed    atomic.Int64
	FilesSkipped   atomic.Int64
	BytesMoved     atomic.Int64
}

// Server is the embedded HTTP API server providing status, rules
// management, and event streaming endpoints.
type Server struct {
	stats       *Stats
	getRules    func() []models.Rule
	eventStore  *store.EventStore
	logger      *log.Logger
	httpServer  *http.Server

	// Event subscribers (WebSocket connections)
	subsMu      sync.RWMutex
	subscribers map[chan models.Result]struct{}

	// Recent events ring buffer
	eventsMu    sync.RWMutex
	recentEvents []models.Result
	maxEvents   int
}

// NewServer creates an API server on the given address.
func NewServer(addr string, stats *Stats, getRules func() []models.Rule, eventStore *store.EventStore, logger *log.Logger) *Server {
	s := &Server{
		stats:       stats,
		getRules:    getRules,
		eventStore:  eventStore,
		logger:      logger,
		subscribers: make(map[chan models.Result]struct{}),
		maxEvents:   200,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/rules", s.handleGetRules)
	mux.HandleFunc("GET /api/events", s.handleGetEvents)
	mux.HandleFunc("GET /api/events/history", s.handleGetHistory)
	mux.HandleFunc("GET /api/ws", s.handleWebSocket)

	// Serve embedded web dashboard at root
	mux.Handle("/", dashboard.Handler())

	s.httpServer = &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	return s
}

// Start begins serving HTTP requests in a goroutine.
func (s *Server) Start() {
	go func() {
		s.logger.Printf("HTTP API listening on %s", s.httpServer.Addr)
		if err := s.httpServer.ListenAndServe(); err != http.ErrServerClosed {
			s.logger.Printf("HTTP server error: %v", err)
		}
	}()
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) {
	s.httpServer.Shutdown(ctx)
	s.logger.Println("HTTP API stopped")
}

// RecordResult records a pipeline result for metrics and event history.
// Also broadcasts to WebSocket subscribers.
func (s *Server) RecordResult(result models.Result) {
	// Update metrics
	switch {
	case result.Error != nil:
		s.stats.FilesFailed.Add(1)
	case result.Method == "skip":
		s.stats.FilesSkipped.Add(1)
	default:
		s.stats.FilesProcessed.Add(1)
		s.stats.BytesMoved.Add(result.BytesMoved)
	}

	// Store in recent events
	s.eventsMu.Lock()
	s.recentEvents = append(s.recentEvents, result)
	if len(s.recentEvents) > s.maxEvents {
		s.recentEvents = s.recentEvents[len(s.recentEvents)-s.maxEvents:]
	}
	s.eventsMu.Unlock()

	// Broadcast to WebSocket subscribers
	s.subsMu.RLock()
	for ch := range s.subscribers {
		select {
		case ch <- result:
		default: // drop if subscriber is slow
		}
	}
	s.subsMu.RUnlock()
}

// handleStatus returns daemon metrics.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	status := map[string]interface{}{
		"uptime":          time.Since(s.stats.StartTime).Round(time.Second).String(),
		"files_processed": s.stats.FilesProcessed.Load(),
		"files_failed":    s.stats.FilesFailed.Load(),
		"files_skipped":   s.stats.FilesSkipped.Load(),
		"bytes_moved":     s.stats.BytesMoved.Load(),
		"rules_count":     len(s.getRules()),
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

// handleGetRules returns the current rule set.
func (s *Server) handleGetRules(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.getRules())
}

// handleGetEvents returns recent events.
func (s *Server) handleGetEvents(w http.ResponseWriter, r *http.Request) {
	s.eventsMu.RLock()
	events := make([]map[string]interface{}, 0, len(s.recentEvents))
	for _, res := range s.recentEvents {
		event := map[string]interface{}{
			"file":      res.Event.FileName,
			"source":    res.Event.SourcePath,
			"dest":      res.Event.DestPath,
			"action":    string(res.Action),
			"method":    res.Method,
			"success":   res.Success,
			"timestamp": res.Event.Timestamp.Format(time.RFC3339),
			"duration":  res.Duration.String(),
			"bytes":     res.BytesMoved,
		}
		if res.Error != nil {
			event["error"] = res.Error.Error()
		}
		if res.Conflict != "" {
			event["conflict"] = res.Conflict
		}
		events = append(events, event)
	}
	s.eventsMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(events)
}

// handleGetHistory queries the SQLite event store for persistent history.
// Query params: since (RFC3339), status (success|error|skipped), limit (int).
func (s *Server) handleGetHistory(w http.ResponseWriter, r *http.Request) {
	if s.eventStore == nil {
		http.Error(w, `{"error":"event store not available"}`, http.StatusServiceUnavailable)
		return
	}

	since := r.URL.Query().Get("since")
	status := r.URL.Query().Get("status")
	limit := 100
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	rows, err := s.eventStore.Query(since, status, limit)
	if err != nil {
		http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rows)
}
