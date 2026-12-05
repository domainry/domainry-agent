package harness

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSanitizedErrorRejectsFreeFormAndUnboundedFields(t *testing.T) {
	for _, spec := range []SanitizedErrorSpec{
		{Code: "Provider Failed", Disposition: ErrorDispositionFailed},
		{Code: strings.Repeat("a", 129), Disposition: ErrorDispositionFailed},
		{Code: "provider_failed", Disposition: "retrying"},
		{Code: "arguments_invalid", Disposition: ErrorDispositionFailed, Issues: []SanitizedErrorIssue{{Keyword: "type"}}},
		{Code: "arguments_invalid", Disposition: ErrorDispositionFailed, Recovery: ErrorRecoveryCorrectArguments, Issues: []SanitizedErrorIssue{{Keyword: strings.Repeat("x", 129)}}},
	} {
		if _, err := NewSanitizedError(spec); !errors.Is(err, ErrSanitizedErrorInvalid) {
			t.Fatalf("accepted invalid sanitized error: %#v, err=%v", spec, err)
		}
	}
}

func TestSanitizedErrorRoundTripIsImmutableAndContentFree(t *testing.T) {
	properties := []string{"record_id"}
	value, err := NewSanitizedError(SanitizedErrorSpec{
		Code:        "arguments_invalid",
		Disposition: ErrorDispositionFailed,
		Recovery:    ErrorRecoveryCorrectArguments,
		Issues:      []SanitizedErrorIssue{{Path: "/record_id", Keyword: "required", Properties: properties}},
	})
	if err != nil {
		t.Fatal(err)
	}
	properties[0] = "mutated"
	issues := value.Issues()
	issues[0].Properties[0] = "mutated-again"
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mutated") || strings.Contains(string(raw), "message") || strings.Contains(string(raw), "stack") {
		t.Fatal("sanitized error exposed mutable or free-form fields", string(raw))
	}
	var decoded SanitizedError
	if err = json.Unmarshal(raw, &decoded); err != nil || decoded.Code() != value.Code() || decoded.Disposition() != value.Disposition() || decoded.Issues()[0].Properties[0] != "record_id" {
		t.Fatalf("round trip changed sanitized error: %#v, err=%v", decoded, err)
	}
}
