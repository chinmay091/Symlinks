package api

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nhooyr.io/websocket"

	"symlinks/internal/models"
)

func TestWebSocketOrigin(t *testing.T) {
	s := NewServer("", &Stats{}, func() []models.Rule { return nil }, nil, log.New(io.Discard, "", 0))
	server := httptest.NewServer(s.httpServer.Handler)
	defer server.Close()

	for origin, want := range map[string]bool{
		server.URL:                 true, // the dashboard itself
		"https://website.example":  false,
		"http://localhost.example": false,
	} {
		conn, _, err := websocket.Dial(context.Background(), strings.Replace(server.URL, "http", "ws", 1)+"/api/ws",
			&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
		if got := err == nil; got != want {
			t.Errorf("connection from %s accepted: %v, want %v", origin, got, want)
		}
		if conn != nil {
			conn.CloseNow()
		}
	}
}
