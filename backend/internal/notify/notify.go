package notify

import (
	"log"
	"strconv"

	"github.com/go-toast/toast"

	"symlinks/internal/models"
)

// NotifyConfig controls which events trigger desktop notifications.
type NotifyConfig struct {
	OnError  bool `json:"on_error"`
	OnMove   bool `json:"on_move"`
	OnReload bool `json:"on_reload"`
}

// DefaultConfig returns the default notification settings.
func DefaultConfig() NotifyConfig {
	return NotifyConfig{
		OnError:  true,
		OnMove:   false,
		OnReload: true,
	}
}

// Notifier sends Windows desktop toast notifications for pipeline events.
type Notifier struct {
	config NotifyConfig
	logger *log.Logger
}

// New creates a Notifier with the given configuration.
func New(config NotifyConfig, logger *log.Logger) *Notifier {
	return &Notifier{config: config, logger: logger}
}

// NotifyResult sends a desktop notification for a pipeline result
// based on the configured notification policy.
func (n *Notifier) NotifyResult(result models.Result) {
	switch {
	case result.Error != nil && n.config.OnError:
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
	n.send("Symlinks Service", message)
}

// send dispatches a Windows toast notification.
func (n *Notifier) send(title, message string) {
	notification := toast.Notification{
		AppID:   "Symlinks",
		Title:   title,
		Message: message,
	}
	if err := notification.Push(); err != nil {
		n.logger.Printf("notification error: %v", err)
	}
}

