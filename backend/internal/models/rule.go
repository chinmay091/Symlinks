package models

// Rule defines a file routing rule with optional rich matching and actions.
// Backward compatible: if Match is nil, AllowedExtensions is used.
// If Actions is empty, the default action is "move to Destination".
type Rule struct {
	Source            string         `json:"source"`
	Destination       string         `json:"destination"`
	AllowedExtensions []string       `json:"allowed_extensions,omitempty"` // backward compat
	Match             *MatchConfig   `json:"match,omitempty"`
	Actions           []ActionConfig `json:"actions,omitempty"`
	OnConflict        ConflictPolicy `json:"on_conflict,omitempty"` // "skip", "overwrite", "rename", "keep_newest"
	Recursive         bool           `json:"recursive,omitempty"`
}

// MatchConfig defines rich matching criteria for a rule.
// All non-zero fields must match (AND logic).
type MatchConfig struct {
	Extensions       []string `json:"extensions,omitempty"`        // e.g. [".pdf", ".docx"]
	Pattern          string   `json:"pattern,omitempty"`           // glob pattern, e.g. "invoice_*"
	Regex            string   `json:"regex,omitempty"`             // regex pattern, e.g. "^report_\\d+"
	MinSizeBytes     int64    `json:"min_size_bytes,omitempty"`    // minimum file size
	MaxSizeBytes     int64    `json:"max_size_bytes,omitempty"`    // maximum file size (0 = unlimited)
	OlderThanMinutes int      `json:"older_than_minutes,omitempty"` // file must be at least this old
}

// ActionConfig defines an action to perform on a matched file.
type ActionConfig struct {
	Type        ActionType `json:"type"`                      // "move", "copy", "rename", "compress"
	Destination string     `json:"destination,omitempty"`     // override rule destination (for move/copy)
	Template    string     `json:"template,omitempty"`        // rename template, e.g. "{date}_{name}{ext}"
	Format      string     `json:"format,omitempty"`          // compression format: "gzip"
}

// ActionType identifies the kind of action to perform.
type ActionType string

const (
	ActionMove     ActionType = "move"
	ActionCopy     ActionType = "copy"
	ActionRename   ActionType = "rename"
	ActionCompress ActionType = "compress"
)

// ConflictPolicy determines what happens when the destination file already exists.
type ConflictPolicy string

const (
	ConflictOverwrite  ConflictPolicy = "overwrite"   // replace destination
	ConflictSkip       ConflictPolicy = "skip"        // don't move, leave source in place
	ConflictRename     ConflictPolicy = "rename"      // auto-suffix: report_1.pdf, report_2.pdf
	ConflictKeepNewest ConflictPolicy = "keep_newest" // compare timestamps, keep newer
)

// EffectiveExtensions returns the extensions to match against.
// Prefers Match.Extensions, falls back to AllowedExtensions for backward compat.
func (r *Rule) EffectiveExtensions() []string {
	if r.Match != nil && len(r.Match.Extensions) > 0 {
		return r.Match.Extensions
	}
	return r.AllowedExtensions
}

// EffectiveConflictPolicy returns the conflict policy, defaulting to rename
// so that an existing file is never replaced unless the rule asks for it.
func (r *Rule) EffectiveConflictPolicy() ConflictPolicy {
	if r.OnConflict == "" {
		return ConflictRename
	}
	return r.OnConflict
}

// EffectiveActions returns the actions to perform. If none configured,
// returns a single "move" action to the rule's Destination.
func (r *Rule) EffectiveActions() []ActionConfig {
	if len(r.Actions) > 0 {
		return r.Actions
	}
	return []ActionConfig{{Type: ActionMove, Destination: r.Destination}}
}

// Has reports whether the rule performs the given action.
func (r *Rule) Has(action ActionType) bool {
	for _, a := range r.EffectiveActions() {
		if a.Type == action {
			return true
		}
	}
	return false
}

// RemovesSource reports whether the rule takes the file out of its source
// folder. Only a rule that does nothing but copy leaves it there.
func (r *Rule) RemovesSource() bool {
	return r.Has(ActionMove) || r.Has(ActionCompress) || !r.Has(ActionCopy)
}

// Destinations returns every folder the rule writes to, except the source
// folder itself (where compress writes when it has no destination).
func (r *Rule) Destinations() []string {
	var dests []string
	for _, a := range r.EffectiveActions() {
		switch {
		case a.Type == ActionRename:
		case a.Destination != "":
			dests = append(dests, a.Destination)
		case a.Type != ActionCompress:
			dests = append(dests, r.Destination)
		}
	}
	if !r.Has(ActionMove) && !r.Has(ActionCopy) && !r.Has(ActionCompress) {
		dests = append(dests, r.Destination) // a lone rename defaults to a move
	}
	return dests
}
