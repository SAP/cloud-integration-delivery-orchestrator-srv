package resource

import "testing"

func TestMatchSelector(t *testing.T) {
	if !MatchSelector(map[string]string{"a": "1"}, map[string]string{"a": "1", "b": "2"}) ||
		MatchSelector(map[string]string{"a": "1", "b": "3"}, map[string]string{"a": "1", "b": "2"}) ||
		MatchSelector(map[string]string{}, map[string]string{"a": "1"}) ||
		MatchSelector(nil, nil) {
		t.Fatal("selector matching")
	}
	prefixed := "delivery.example.com/tier"
	if !MatchSelector(map[string]string{prefixed: "prod"}, map[string]string{prefixed: "prod", "tier": "test"}) ||
		MatchSelector(map[string]string{"tier": "prod"}, map[string]string{prefixed: "prod"}) ||
		MatchSelector(map[string]string{prefixed: "prod"}, map[string]string{"tier": "prod"}) ||
		MatchSelector(map[string]string{"a": ""}, nil) ||
		!MatchSelector(map[string]string{"a": ""}, map[string]string{"a": ""}) {
		t.Fatal("full keys and empty values must match exactly, including key presence")
	}
}
