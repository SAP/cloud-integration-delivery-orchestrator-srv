package resource

// MatchSelector reports whether labels contain every key/value of selector (AND).
// Prefixed keys are ordinary strings: no prefix stripping or special matching.
// An empty selector matches nothing. This helper does not validate either map.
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
