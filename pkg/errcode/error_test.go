package errcode

import (
	"errors"
	"fmt"
	"testing"
)

func TestWithDetails(t *testing.T) {
	if got := WithDetails(nil, map[string]string{"a": "b"}); got != nil {
		t.Fatalf("WithDetails(nil) = %v, want nil", got)
	}

	// Unclassified infrastructure errors must remain non-APIError (500),
	// never silently downgraded to KindInvalid (400) (P7-R3-M1).
	rawErr := errors.New("connection reset by peer")
	gotRaw := WithDetails(rawErr, map[string]string{"stale": "preview"})
	if gotRaw != rawErr {
		t.Fatalf("WithDetails on non-APIError must return original error unchanged, got %v", gotRaw)
	}
	var apiErr APIError
	if errors.As(gotRaw, &apiErr) {
		t.Fatalf("non-APIError must not become APIError after WithDetails: %+v", apiErr.APIStatus())
	}

	// Direct and fmt.Errorf-wrapped APIError preserve Kind, Code, and errors.Is.
	sentinel := NewInvalid("TENANT_INVALID", "tenant definition is invalid")
	wrapped := fmt.Errorf("context: %w", sentinel)
	payload := map[string]int{"violations": 2}
	detailed := WithDetails(wrapped, payload)
	if !errors.Is(detailed, sentinel) {
		t.Fatalf("errors.Is(detailed, sentinel) = false")
	}
	if !errors.As(detailed, &apiErr) {
		t.Fatalf("detailed must implement APIError")
	}
	st := apiErr.APIStatus()
	if st.Kind != KindInvalid || st.Code != "TENANT_INVALID" || st.Details == nil {
		t.Fatalf("unexpected APIStatus: %+v", st)
	}

	// Multi-wrapped (errors.Join) APIError is also matched via stdlib errors.As.
	joined := errors.Join(errors.New("other"), NewConflict("RULE_CONFLICT", "conflict"))
	detailedJoined := WithDetails(joined, payload)
	if !errors.As(detailedJoined, &apiErr) || apiErr.APIStatus().Kind != KindConflict || apiErr.APIStatus().Code != "RULE_CONFLICT" {
		t.Fatalf("errors.Join APIError not preserved: %+v", apiErr)
	}
}
