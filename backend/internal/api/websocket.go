package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"nhooyr.io/websocket"

	"symlinks/internal/models"
)

// handleWebSocket upgrades the connection to WebSocket and streams
// pipeline results in real time. Each connected client receives
// events as JSON objects.
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// The default options only accept pages served from this same address.
	// Otherwise any website open in the browser could read the file feed.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.logger.Printf("websocket accept error: %v", err)
		return
	}
	defer conn.CloseNow()

	s.logger.Println("websocket client connected")

	// Subscribe to events
	ch := make(chan models.Result, 32)
	s.subsMu.Lock()
	s.subscribers[ch] = struct{}{}
	s.subsMu.Unlock()

	defer func() {
		s.subsMu.Lock()
		delete(s.subscribers, ch)
		s.subsMu.Unlock()
		close(ch)
		s.logger.Println("websocket client disconnected")
	}()

	ctx := r.Context()

	for {
		select {
		case result, ok := <-ch:
			if !ok {
				return
			}
			if err := writeResultJSON(ctx, conn, result); err != nil {
				return
			}
		case <-ctx.Done():
			conn.Close(websocket.StatusNormalClosure, "server shutting down")
			return
		}
	}
}

// writeResultJSON serializes a Result to JSON and writes it to the WebSocket.
func writeResultJSON(ctx context.Context, conn *websocket.Conn, result models.Result) error {
	event := map[string]interface{}{
		"file":      result.Event.FileName,
		"source":    result.Event.SourcePath,
		"dest":      result.Event.DestPath,
		"action":    string(result.Action),
		"method":    result.Method,
		"success":   result.Success,
		"timestamp": result.Event.Timestamp.Format(time.RFC3339),
		"duration":  result.Duration.String(),
		"bytes":     result.BytesMoved,
	}
	if result.Error != nil {
		event["error"] = result.Error.Error()
	}

	data, err := json.Marshal(event)
	if err != nil {
		return err
	}

	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	return conn.Write(writeCtx, websocket.MessageText, data)
}
