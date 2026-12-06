package topology

import (
	"fmt"
	"regexp"
	"sort"
)

const maxLabelLen = 63

var labelPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)

// ValidateLabelKey checks a label key: 1–63 chars of letters, digits, '-', '_', '.',
// starting and ending with a letter or digit.
func ValidateLabelKey(k string) error {
	if k == "" || len(k) > maxLabelLen || !labelPattern.MatchString(k) {
		return fmt.Errorf("invalid label key %q: 1-%d characters of letters, digits, '-', '_', '.', starting and ending with a letter or digit", k, maxLabelLen)
	}
	return nil
}

// ValidateLabelValue checks a label value: same rules as keys, but may be empty.
func ValidateLabelValue(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > maxLabelLen || !labelPattern.MatchString(v) {
		return fmt.Errorf("invalid label value %q: up to %d characters of letters, digits, '-', '_', '.', starting and ending with a letter or digit", v, maxLabelLen)
	}
	return nil
}

// ValidateLabels validates every key and value, reporting keys in sorted order.
func ValidateLabels(labels map[string]string) error {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := ValidateLabelKey(k); err != nil {
			return err
		}
		if err := ValidateLabelValue(labels[k]); err != nil {
			return err
		}
	}
	return nil
}

// MatchSelector reports whether labels contain every key/value of selector (AND).
func MatchSelector(selector, labels map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		lv, ok := labels[k]
		if !ok || lv != v {
			return false
		}
	}
	return true
}
