package rules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"symlinks/internal/models"
)

// Load reads and parses rules from the given JSON file path.
// Returns the parsed rules or an error if the file cannot be
// read, contains invalid JSON, or has a rule that is not safe to run.
func Load(path string) ([]models.Rule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading rules file: %w", err)
	}

	// Notepad and PowerShell save UTF-8 with a byte-order mark
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	// Handle empty file gracefully
	if len(data) == 0 {
		return []models.Rule{}, nil
	}

	var rules []models.Rule
	if err := json.Unmarshal(data, &rules); err != nil {
		return nil, fmt.Errorf("parsing rules JSON: %w", err)
	}
	for i, rule := range rules {
		if err := validate(rule); err != nil {
			return nil, fmt.Errorf("rule %d: %w", i+1, err)
		}
	}
	return rules, nil
}

// validate rejects rules that would put files somewhere unintended.
func validate(rule models.Rule) error {
	switch rule.OnConflict {
	case "", models.ConflictSkip, models.ConflictOverwrite, models.ConflictRename, models.ConflictKeepNewest:
	default:
		return fmt.Errorf("unknown on_conflict %q (use rename, skip, overwrite or keep_newest)", rule.OnConflict)
	}
	if rule.Source == "" {
		return fmt.Errorf("source is empty")
	}
	for _, dest := range rule.Destinations() {
		if dest == "" {
			return fmt.Errorf("destination is empty")
		}
		if samePath(dest, rule.Source) {
			return fmt.Errorf("destination is the same folder as source: %s", rule.Source)
		}
	}
	return nil
}
