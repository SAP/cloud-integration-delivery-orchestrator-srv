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
