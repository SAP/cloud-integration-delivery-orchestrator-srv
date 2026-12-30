package tenant

import "testing"

func TestValidateDefinition(t *testing.T) {
	valid := Definition{
		Name:          "cpi-mmt-dev",
		CfApiEndpoint: "HTTPS://API.CF.EU10.HANA.ONDEMAND.COM/",
		CfOrg:         "11111111-2222-3333-4444-aaaaaaaaaaaa",
		CfSpace:       "55555555-6666-7777-8888-bbbbbbbbbbbb",
		Labels:        map[string]string{"env": "dev"},
	}
	out, issues := ValidateDefinition(valid)
	if len(issues) != 0 {
		t.Fatalf("expected valid definition, got issues: %+v", issues)
	}
	if out.CfApiEndpoint != "https://api.cf.eu10.hana.ondemand.com" {
		t.Fatalf("CfApiEndpoint = %q, want normalized scheme+host", out.CfApiEndpoint)
	}

	// Uppercase UUID must be rejected (never silently mutated).
	upperUUID := valid
	upperUUID.CfOrg = "11111111-2222-3333-4444-AAAAAAAAAAAA"
	_, issues = ValidateDefinition(upperUUID)
	if len(issues) != 1 || issues[0].Code != IssueInvalidCfOrg {
		t.Fatalf("expected IssueInvalidCfOrg for uppercase UUID, got %+v", issues)
	}

	// Missing fields and invalid name/labels report structured issues.
	_, issues = ValidateDefinition(Definition{Name: "Bad Name", Labels: map[string]string{"bad key": "x"}})
	if len(issues) != 5 {
		t.Fatalf("expected 5 validation issues, got %d: %+v", len(issues), issues)
	}

	// Immutable update checks reject name or CF triplet changes while permitting label edits.
	same := out
	same.Labels = map[string]string{"env": "prod"}
	if imm := ValidateImmutableUpdate(out, same); len(imm) != 0 {
		t.Fatalf("label-only update should pass immutability check, got %+v", imm)
	}
	changed := out
	changed.Name = "other"
	changed.CfSpace = "99999999-6666-7777-8888-bbbbbbbbbbbb"
	imm := ValidateImmutableUpdate(out, changed)
	if len(imm) != 2 || imm[0].Code != IssueNameImmutable || imm[1].Code != IssueCfIdentityImmutable {
		t.Fatalf("expected name + cf identity immutability issues, got %+v", imm)
	}
}
