package resource

import (
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	for _, name := range []string{"a", "0", "commerce-prod", "commerce.prod", "2608-hotfix", "a-b.c1", strings.Repeat("a", MaxNameLength)} {
		if err := ValidateName(name); err != nil {
			t.Errorf("valid name %q: %v", name, err)
		}
	}
	for _, name := range []string{
		"", " ", "Prod", "生产", "prod_test", "prod test", " prod", "prod ",
		"-prod", "prod-", ".prod", "prod.", "prod..test", "prod.-test", "prod-.test",
		"prod/test", `prod\test`, "prod\ntest", "prod\ttest", "prod\x00test",
		strings.Repeat("a", MaxNameLength+1),
	} {
		if err := ValidateName(name); err == nil {
			t.Errorf("invalid name %q accepted", name)
		}
	}
}

func TestValidateLabelKey(t *testing.T) {
	prefix := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
	for _, key := range []string{"a", "0", "Tier", "a.b_c-d", strings.Repeat("a", 63), "delivery.example.com/tier", "example.com/Tier_V1", prefix + "/" + strings.Repeat("a", 63)} {
		if err := ValidateLabelKey(key); err != nil {
			t.Errorf("valid key %q: %v", key, err)
		}
	}
	for _, key := range []string{
		"", " ", "-a", "a-", "a b", " tier", "tier ", "生产", strings.Repeat("a", 64),
		"/tier", "example.com/", "example.com/a/b", "Example.com/tier", "example_com/tier",
		"-example.com/tier", "example..com/tier", "example.com/" + strings.Repeat("a", 64), prefix + "d/tier",
	} {
		if err := ValidateLabelKey(key); err == nil {
			t.Errorf("invalid key %q accepted", key)
		}
	}
}

func TestValidateLabelValue(t *testing.T) {
	for _, value := range []string{"", "a", "0", "prod", "Prod_1.2", "a-b", strings.Repeat("v", 63)} {
		if err := ValidateLabelValue(value); err != nil {
			t.Errorf("valid value %q: %v", value, err)
		}
	}
	for _, value := range []string{" ", "-v", "v-", "v/w", "a b", " prod", "prod ", "生产", "a\nb", strings.Repeat("v", 64)} {
		if err := ValidateLabelValue(value); err == nil {
			t.Errorf("invalid value %q accepted", value)
		}
	}
}

func TestValidateLabels(t *testing.T) {
	for _, labels := range []map[string]string{nil, {}, {"tier": "prod", "a.b_c-d": "", "x": "1.2", "delivery.example.com/Tier": "Prod"}} {
		if err := ValidateLabels(labels); err != nil {
			t.Fatalf("valid labels %v: %v", labels, err)
		}
	}
	for _, labels := range []map[string]string{{"": "x"}, {"-a": "x"}, {"a-": "x"}, {"a b": "x"}, {"k": "-v"}, {"k": "v/w"}, {strings.Repeat("a", 64): "x"}, {"k": strings.Repeat("v", 64)}} {
		if err := ValidateLabels(labels); err == nil {
			t.Fatalf("invalid labels accepted: %v", labels)
		}
	}
	if err := ValidateLabels(map[string]string{"-b": "x", "-a": "x"}); err == nil || !strings.Contains(err.Error(), `invalid label key "-a"`) {
		t.Fatalf("must report the first invalid key in sorted order: %v", err)
	}
	labels := map[string]string{"delivery.example.com/Tier": "Prod"}
	if err := ValidateLabels(labels); err != nil || labels["delivery.example.com/Tier"] != "Prod" || len(labels) != 1 {
		t.Fatalf("validation must not normalize keys or values: %v (%v)", labels, err)
	}
}
