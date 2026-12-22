package notify

import (
	"log"
	"strconv"
	"time"

	"github.com/go-toast/toast"

	"symlinks/internal/models"
)

// NotifyConfig controls which events trigger desktop notifications.
type NotifyConfig struct {
	OnError   bool `json:"on_error"`
	OnMove    bool `json:"on_move"`
	OnReload  bool `json:"on_reload"`
	OnService bool `json:"on_service"`
}

// DefaultConfig returns the default notification settings.
func DefaultConfig() NotifyConfig {
	return NotifyConfig{
		OnError:   true,
		OnMove:    false,
		OnReload:  true,
		OnService: true,
	}
}

// errorInterval limits error notifications. When a destination drive is
// missing, every file fails at once; the rest are in the log and dashboard.
const errorInterval = time.Minute

// Notifier sends Windows desktop toast notifications for pipeline events.
type Notifier struct {
	config    NotifyConfig
	logger    *log.Logger
	send      func(title, message string)
	lastError time.Time
}

// New creates a Notifier with the given configuration.
func New(config NotifyConfig, logger *log.Logger) *Notifier {
	n := &Notifier{config: config, logger: logger}
	n.send = n.toast
	return n
}

// NotifyResult sends a desktop notification for a pipeline result
// based on the configured notification policy. It must not be called
// concurrently.
func (n *Notifier) NotifyResult(result models.Result) {
	switch {
	case result.Error != nil && n.config.OnError:
		if time.Since(n.lastError) < errorInterval {
			return
		}
		n.lastError = time.Now()
		n.send("File Error",
			"Failed to process '"+result.Event.FileName+"': "+result.Error.Error())

	case result.Success && result.Method != "skip" && result.Method != "dry_run" && n.config.OnMove:
		n.send("File Moved",
			"'"+result.Event.FileName+"' moved to "+result.Event.Rule.Destination)
	}
}

// NotifyReload sends a notification when rules are hot-reloaded.
func (n *Notifier) NotifyReload(ruleCount int) {
	if !n.config.OnReload {
		return
	}
	n.send("Rules Reloaded",
		"Loaded "+strconv.Itoa(ruleCount)+" rule(s) from rules.json")
}

// NotifyServiceEvent sends a notification for service lifecycle events.
func (n *Notifier) NotifyServiceEvent(message string) {
	if !n.config.OnService {
		return
	}
	n.send("Symlinks Service", message)
}

// toast dispatches a Windows toast notification.
func (n *Notifier) toast(title, message string) {
	notification := toast.Notification{
		AppID:   "Symlinks",
		Title:   title,
		Message: message,
	}
	if err := notification.Push(); err != nil {
		n.logger.Printf("notification error: %v", err)
	}
}

