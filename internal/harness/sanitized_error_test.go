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

func TestParseToolRejectionAcceptsOnlyCodeOwnedContracts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code     string
		recovery ErrorRecovery
	}{
		{code: "arguments_invalid", recovery: ErrorRecoveryCorrectArguments},
		{code: "run_plan_step_unexpected", recovery: ErrorRecoveryFollowPlan},
		{code: "execution_limit"},
	}
	for _, test := range tests {
		failure, err := NewSanitizedError(SanitizedErrorSpec{Code: test.code, Disposition: ErrorDispositionFailed, Recovery: test.recovery})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(failure)
		if err != nil {
			t.Fatal(err)
		}
		rejection, valid := ParseToolRejection("failed", "", test.code, raw)
		if !valid || rejection.Code() != test.code || !ReservedToolRejectionCode(test.code) {
			t.Fatalf("code=%s rejection=%+v valid=%t", test.code, rejection, valid)
		}
	}

	invalid := []struct {
		status, completion, code string
		content                  []byte
	}{
		{status: "completed", code: "execution_limit", content: []byte(`{"kind":"sanitized_error","code":"execution_limit","disposition":"failed"}`)},
		{status: "failed", completion: "complete", code: "execution_limit", content: []byte(`{"kind":"sanitized_error","code":"execution_limit","disposition":"failed"}`)},
		{status: "failed", code: "tool_failed", content: []byte(`{"kind":"sanitized_error","code":"tool_failed","disposition":"failed"}`)},
		{status: "failed", code: "execution_limit", content: []byte(`{"kind":"sanitized_error","code":"execution_limit","disposition":"failed","recovery":"follow_plan"}`)},
	}
	for index, test := range invalid {
		if _, valid := ParseToolRejection(test.status, test.completion, test.code, test.content); valid {
			t.Fatalf("invalid rejection %d was accepted", index)
		}
	}
}
