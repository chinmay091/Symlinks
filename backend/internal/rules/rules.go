package rules

import (
	"encoding/json"
	"fmt"
	"os"

	"symlinks/internal/models"
)

// Load reads and parses rules from the given JSON file path.
// Returns the parsed rules or an error if the file cannot be
// read or contains invalid JSON.
func Load(path string) ([]models.Rule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading rules file: %w", err)
	}

	// Handle empty file gracefully
	if len(data) == 0 {
		return []models.Rule{}, nil
	}

	var rules []models.Rule
	if err := json.Unmarshal(data, &rules); err != nil {
		return nil, fmt.Errorf("parsing rules JSON: %w", err)
	}
	return rules, nil
}
