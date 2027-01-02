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

func TestValidateUUID(t *testing.T) {
	if err := ValidateUUID("cfOrg", "11111111-2222-3333-4444-abcdef012345"); err != nil {
		t.Fatalf("valid lowercase UUID rejected: %v", err)
	}
	for _, bad := range []string{
		"",
		"11111111-2222-3333-4444-ABCDEF012345", // uppercase rejected without silent mutation
		" 11111111-2222-3333-4444-abcdef012345",
		"11111111-2222-3333-4444-abcdef012345 ",
		"not-a-uuid",
		"11111111222233334444abcdef012345",
	} {
		if err := ValidateUUID("cfOrg", bad); err == nil {
			t.Errorf("invalid UUID %q accepted", bad)
		}
	}
}

func TestValidateCfEndpoint(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"https://api.cf.eu10.hana.ondemand.com", "https://api.cf.eu10.hana.ondemand.com"},
		{"HTTPS://API.CF.EU10.HANA.ONDEMAND.COM///", "https://api.cf.eu10.hana.ondemand.com"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080"},
	}
	for _, tc := range valid {
		got, err := ValidateCfEndpoint(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ValidateCfEndpoint(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"",
		" https://api.cf.example",
		"https://api.cf.example ",
		"ftp://api.cf.example",
		"api.cf.example",
		"https://user:pass@api.cf.example",
		"https://api.cf.example?foo=bar",
		"https://api.cf.example#frag",
		"https://api.cf.example/v3",
		"https://api.cf.example/v3/",
		"https://api.cf.example/a/b",
	} {
		if got, err := ValidateCfEndpoint(bad); err == nil {
			t.Errorf("ValidateCfEndpoint(%q) = %q, want error", bad, got)
		}
	}
}
