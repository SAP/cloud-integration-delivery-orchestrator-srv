package resource

import (
	"errors"
	"strings"
	"testing"
)

type sampleDoc struct {
	SchemaVersion int    `yaml:"schemaVersion"`
	Kind          string `yaml:"kind"`
	Name          string `yaml:"name"`
	Count         int    `yaml:"count"`
}

func decodeSample(raw string) (DecodedDocument[sampleDoc], error) {
	return DecodeSingleYAML(
		[]byte(raw),
		"Sample",
		1,
		func(d sampleDoc) bool { return d == (sampleDoc{}) },
		func(d sampleDoc) (string, int) { return d.Kind, d.SchemaVersion },
	)
}

func TestDecodeSingleYAML(t *testing.T) {
	t.Run("valid YAML and JSON", func(t *testing.T) {
		d, err := decodeSample("schemaVersion: 1\nkind: Sample\nname: demo\ncount: 3\n")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(d.Errors) != 0 || len(d.Warnings) != 0 {
			t.Fatalf("unexpected issues: errors=%v warnings=%v", d.Errors, d.Warnings)
		}
		if d.Doc.Name != "demo" || d.Doc.Count != 3 {
			t.Fatalf("unexpected doc: %+v", d.Doc)
		}

		dj, err := decodeSample(`{"schemaVersion":1,"kind":"Sample","name":"demo","count":2}`)
		if err != nil || len(dj.Errors) != 0 || dj.Doc.Count != 2 {
			t.Fatalf("json decode failed: doc=%+v err=%v", dj, err)
		}
	})

	t.Run("unknown field becomes warning, type error becomes error", func(t *testing.T) {
		d, err := decodeSample("schemaVersion: 1\nkind: Sample\nname: demo\nextra: true\ncount: not-a-number\n")
		if err != nil {
			t.Fatalf("unexpected stream err: %v", err)
		}
		if len(d.Warnings) != 1 || d.Warnings[0].Code != IssueCodeUnknownField {
			t.Fatalf("expected 1 unknown field warning, got %+v", d.Warnings)
		}
		if len(d.Errors) != 1 || d.Errors[0].Code != IssueCodeParse {
			t.Fatalf("expected 1 parse error, got %+v", d.Errors)
		}
	})

	t.Run("wrong kind and schemaVersion", func(t *testing.T) {
		d, err := decodeSample("schemaVersion: 2\nkind: Other\nunknown: 1\n")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(d.Warnings) != 0 {
			t.Fatalf("expected warnings cleared on wrong kind, got %+v", d.Warnings)
		}
		if len(d.Errors) != 2 {
			t.Fatalf("expected 2 errors, got %+v", d.Errors)
		}
	})

	t.Run("empty or multi-document rejected", func(t *testing.T) {
		if _, err := decodeSample(""); !errors.Is(err, ErrDocumentCountInvalid) {
			t.Fatalf("empty: got %v, want ErrDocumentCountInvalid", err)
		}
		multi := "schemaVersion: 1\nkind: Sample\nname: a\n---\nschemaVersion: 1\nkind: Sample\nname: b\n"
		if _, err := decodeSample(multi); !errors.Is(err, ErrDocumentCountInvalid) {
			t.Fatalf("multi: got %v, want ErrDocumentCountInvalid", err)
		}
	})

	t.Run("generic Document[T] flattens JSON and YAML via yaml inline", func(t *testing.T) {
		type inner struct {
			Name  string            `yaml:"name"`
			Count int               `yaml:"count"`
			Tags  map[string]string `yaml:"tags,omitempty"`
		}
		decodeDoc := func(raw string) (DecodedDocument[Document[inner]], error) {
			return DecodeSingleYAML(
				[]byte(raw),
				"Demo",
				1,
				func(d Document[inner]) bool { return d.SchemaVersion == 0 && d.Kind == "" && d.Spec.Name == "" && d.Spec.Count == 0 && len(d.Spec.Tags) == 0 },
				func(d Document[inner]) (string, int) { return d.Kind, d.SchemaVersion },
			)
		}
		j, err := decodeDoc(`{"schemaVersion":1,"kind":"Demo","name":"alpha","count":4,"tags":{"env":"prod"}}`)
		if err != nil || len(j.Errors) != 0 || j.Doc.Spec.Name != "alpha" || j.Doc.Spec.Count != 4 || j.Doc.Spec.Tags["env"] != "prod" {
			t.Fatalf("json Document[T] failed: %+v %v", j, err)
		}
		encoded, err := EncodeYAML(NewDocument(1, "Demo", j.Doc.Spec))
		if err != nil {
			t.Fatalf("encode Document[T]: %v", err)
		}
		if strings.Contains(string(encoded), "spec:") || !strings.Contains(string(encoded), "name: alpha") {
			t.Fatalf("Document[T] must encode flat (D27), got:\n%s", encoded)
		}
		y, err := decodeDoc(string(encoded))
		if err != nil || len(y.Errors) != 0 || y.Doc.Spec.Name != "alpha" || y.Doc.Spec.Tags["env"] != "prod" {
			t.Fatalf("yaml round-trip Document[T] failed: %+v %v", y, err)
		}
	})
}

func TestValidateCfEndpointAndUUID(t *testing.T) {
	got, err := ValidateCfEndpoint("HTTPS://API.CF.EU10.HANA.ONDEMAND.COM///")
	if err != nil || got != "https://api.cf.eu10.hana.ondemand.com" {
		t.Fatalf("ValidateCfEndpoint = (%q, %v)", got, err)
	}
	if _, err := ValidateCfEndpoint(" https://api.cf.eu10.hana.ondemand.com"); err == nil {
		t.Fatal("expected whitespace rejected")
	}
	if _, err := ValidateCfEndpoint("ftp://api.cf.eu10.hana.ondemand.com"); err == nil {
		t.Fatal("expected ftp scheme rejected")
	}
	if _, err := ValidateCfEndpoint("https://api.cf.eu10.hana.ondemand.com?foo=1"); err == nil {
		t.Fatal("expected query rejected")
	}

	if err := ValidateUUID("cfOrg", "11111111-2222-3333-4444-aaaaaaaaaaaa"); err != nil {
		t.Fatalf("valid lowercase UUID rejected: %v", err)
	}
	if err := ValidateUUID("cfOrg", "11111111-2222-3333-4444-AAAAAAAAAAAA"); err == nil {
		t.Fatal("expected uppercase UUID rejected (never silently mutated)")
	}
	if err := ValidateUUID("cfOrg", "not-a-uuid"); err == nil {
		t.Fatal("expected invalid UUID rejected")
	}
}
