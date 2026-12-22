package rules

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"symlinks/internal/models"
)

// Match returns the first rule that accepts the file. If none does, reason
// says why the last rule covering its folder and extension turned it down
// (empty if no rule covers it).
func Match(path string, info fs.FileInfo, ruleList []models.Rule) (rule models.Rule, reason string, ok bool) {
	if isSystemFile(info) {
		return models.Rule{}, "", false
	}
	for _, rule := range ruleList {
		if !covers(rule, path, ruleList) {
			continue
		}
		reason = Reject(rule, filepath.Base(path), info.Size(), info.ModTime())
		if reason == "" {
			return rule, "", true
		}
	}
	return models.Rule{}, reason, false
}

// Covered reports whether any rule covers the file's folder and extension.
func Covered(path string, ruleList []models.Rule) bool {
	for _, rule := range ruleList {
		if covers(rule, path, ruleList) {
			return true
		}
	}
	return false
}

// InRecursiveSource reports whether dir is a subfolder that a recursive rule
// reaches.
func InRecursiveSource(dir string, ruleList []models.Rule) bool {
	for _, rule := range ruleList {
		if rule.Recursive && inside(rule.Source, dir) {
			return true
		}
	}
	return false
}

// covers checks everything that can be decided from the path alone.
func covers(rule models.Rule, path string, ruleList []models.Rule) bool {
	if rule.Recursive {
		if !inside(rule.Source, path) {
			return false
		}
	} else if !samePath(rule.Source, filepath.Dir(path)) {
		return false
	}

	ext := strings.ToLower(filepath.Ext(path))
	if ext == models.TempSuffix {
		return false
	}
	if ext == ".gz" && rule.Has(models.ActionCompress) {
		return false // our own output, or already compressed
	}
	if exts := rule.EffectiveExtensions(); len(exts) > 0 && !containsFold(exts, ext) {
		return false
	}

	// A destination nested in this source holds files that are already filed.
	// A destination that *is* this source is a chain of rules, which is fine.
	for _, other := range ruleList {
		for _, dest := range other.Destinations() {
			if inside(rule.Source, dest) && inside(dest, path) {
				return false
			}
		}
	}
	return true
}

// Reject checks the rule's match criteria and returns why the file fails
// them, or "" if it passes. All non-zero criteria must pass (AND logic).
func Reject(rule models.Rule, fileName string, size int64, modTime time.Time) string {
	mc := rule.Match
	if mc == nil {
		return ""
	}

	if ext := strings.ToLower(filepath.Ext(fileName)); len(mc.Extensions) > 0 && !containsFold(mc.Extensions, ext) {
		return fmt.Sprintf("ext '%s' not in %v", ext, mc.Extensions)
	}

	if mc.Pattern != "" {
		matched, err := filepath.Match(mc.Pattern, fileName)
		if err != nil {
			return fmt.Sprintf("bad glob pattern '%s': %v", mc.Pattern, err)
		}
		if !matched {
			return fmt.Sprintf("glob '%s' didn't match", mc.Pattern)
		}
	}

	if mc.Regex != "" {
		matched, err := regexp.MatchString(mc.Regex, fileName)
		if err != nil {
			return fmt.Sprintf("bad regex '%s': %v", mc.Regex, err)
		}
		if !matched {
			return fmt.Sprintf("regex '%s' didn't match", mc.Regex)
		}
	}

	if mc.MinSizeBytes > 0 && size < mc.MinSizeBytes {
		return fmt.Sprintf("size %d < min %d", size, mc.MinSizeBytes)
	}
	if mc.MaxSizeBytes > 0 && size > mc.MaxSizeBytes {
		return fmt.Sprintf("size %d > max %d", size, mc.MaxSizeBytes)
	}

	if mc.OlderThanMinutes > 0 {
		age := time.Since(modTime)
		required := time.Duration(mc.OlderThanMinutes) * time.Minute
		if age < required {
			return fmt.Sprintf("age %s < required %s", age.Round(time.Second), required)
		}
	}
	return ""
}

func containsFold(list []string, s string) bool {
	for _, item := range list {
		if strings.EqualFold(item, s) {
			return true
		}
	}
	return false
}

// samePath compares two paths the way Windows does, ignoring case.
func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// inside reports whether path is somewhere below dir (not dir itself).
func inside(dir, path string) bool {
	prefix := strings.ToLower(filepath.Clean(dir))
	if !strings.HasSuffix(prefix, string(filepath.Separator)) { // a drive root already ends in one
		prefix += string(filepath.Separator)
	}
	path = strings.ToLower(filepath.Clean(path))
	return len(path) > len(prefix) && strings.HasPrefix(path, prefix)
}

// isSystemFile reports whether Windows marks the file as its own, such as
// the desktop.ini in every Downloads folder.
func isSystemFile(info fs.FileInfo) bool {
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && attrs.FileAttributes&syscall.FILE_ATTRIBUTE_SYSTEM != 0
}
