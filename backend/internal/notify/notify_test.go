package notify

import (
	"errors"
	"testing"

	"symlinks/internal/models"
)

func TestManyErrorsSendOneNotification(t *testing.T) {
	n := New(DefaultConfig(), nil)
	sent := 0
	n.send = func(title, message string) { sent++ }
	for range 100 {
		n.NotifyResult(models.Result{Error: errors.New("drive is missing")})
	}
	if sent != 1 {
		t.Fatalf("%d notifications for a burst of errors, want 1", sent)
	}
	n.lastError = n.lastError.Add(-2 * errorInterval)
	n.NotifyResult(models.Result{Error: errors.New("later")})
	if sent != 2 {
		t.Fatalf("a later error was not notified")
	}
}
