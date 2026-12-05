package harness

import (
	"encoding/json"
	"errors"
	"fmt"
)

var ErrSanitizedErrorInvalid = errors.New("sanitized error invalid")

type ErrorDisposition string
type ErrorRecovery string

const (
	ErrorDispositionFailed    ErrorDisposition = "failed"
	ErrorDispositionUncertain ErrorDisposition = "uncertain"

	ErrorRecoveryCorrectArguments ErrorRecovery = "correct_arguments"
	ErrorRecoveryFollowPlan       ErrorRecovery = "follow_plan"
)

type SanitizedErrorIssue struct {
	Path       string   `json:"path,omitempty"`
	Keyword    string   `json:"keyword"`
	Properties []string `json:"properties,omitempty"`
	Expected   []string `json:"expected,omitempty"`
}

type SanitizedErrorSpec struct {
	Code        string
	Disposition ErrorDisposition
	Recovery    ErrorRecovery
	Issues      []SanitizedErrorIssue
}

type sanitizedErrorWire struct {
	Kind        string                `json:"kind"`
	Code        string                `json:"code"`
	Disposition ErrorDisposition      `json:"disposition"`
	Recovery    ErrorRecovery         `json:"recovery,omitempty"`
	Issues      []SanitizedErrorIssue `json:"issues,omitempty"`
}

// SanitizedError is the only error payload that may be projected into model
// context. It deliberately has no free-form message, provider body or stack.
// Private fields make the bounds and vocabulary constructor-owned.
type SanitizedError struct {
	code        string
	disposition ErrorDisposition
	recovery    ErrorRecovery
	issues      []SanitizedErrorIssue
}

func NewSanitizedError(spec SanitizedErrorSpec) (SanitizedError, error) {
	value := SanitizedError{
		code:        spec.Code,
		disposition: spec.Disposition,
		recovery:    spec.Recovery,
		issues:      cloneSanitizedErrorIssues(spec.Issues),
	}
	if !value.Valid() {
		return SanitizedError{}, ErrSanitizedErrorInvalid
	}
	return value, nil
}

func (value SanitizedError) Code() string                  { return value.code }
func (value SanitizedError) Disposition() ErrorDisposition { return value.disposition }
func (value SanitizedError) Recovery() ErrorRecovery       { return value.recovery }
func (value SanitizedError) Issues() []SanitizedErrorIssue {
	return cloneSanitizedErrorIssues(value.issues)
}

func (value SanitizedError) Valid() bool {
	if !sanitizedErrorCode(value.code) {
		return false
	}
	switch value.disposition {
	case ErrorDispositionFailed, ErrorDispositionUncertain:
	default:
		return false
	}
	if value.recovery != "" && value.recovery != ErrorRecoveryCorrectArguments && value.recovery != ErrorRecoveryFollowPlan {
		return false
	}
	if len(value.issues) > 4 || len(value.issues) > 0 && value.recovery != ErrorRecoveryCorrectArguments {
		return false
	}
	for _, issue := range value.issues {
		if !stableOptionalSnapshotText(issue.Path, 256) || !stableSnapshotText(issue.Keyword, 128) || !sanitizedErrorNames(issue.Properties) || !sanitizedErrorNames(issue.Expected) {
			return false
		}
	}
	return true
}

func (value SanitizedError) MarshalJSON() ([]byte, error) {
	if !value.Valid() {
		return nil, ErrSanitizedErrorInvalid
	}
	return json.Marshal(sanitizedErrorWire{
		Kind:        "sanitized_error",
		Code:        value.code,
		Disposition: value.disposition,
		Recovery:    value.recovery,
		Issues:      value.Issues(),
	})
}

func (value *SanitizedError) UnmarshalJSON(raw []byte) error {
	if value == nil {
		return ErrSanitizedErrorInvalid
	}
	var wire sanitizedErrorWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrSanitizedErrorInvalid, err)
	}
	if wire.Kind != "sanitized_error" {
		return ErrSanitizedErrorInvalid
	}
	decoded, err := NewSanitizedError(SanitizedErrorSpec{Code: wire.Code, Disposition: wire.Disposition, Recovery: wire.Recovery, Issues: wire.Issues})
	if err != nil {
		return err
	}
	*value = decoded
	return nil
}

// ToolRejection is a code-owned refusal recorded before a proposed model Tool
// call reaches authorization or execution. Keeping this vocabulary here makes
// persistence, trajectory evaluation and external-result sanitization share
// one fail-closed contract instead of inferring execution from an error string.
type ToolRejection struct {
	code string
}

func (value ToolRejection) Code() string { return value.code }

func ReservedToolRejectionCode(code string) bool {
	switch code {
	case "arguments_invalid", "run_plan_step_unexpected", "execution_limit":
		return true
	default:
		return false
	}
}

// ParseToolRejection accepts only the exact bounded payloads emitted by the
// Harness before Tool execution. External Tool owners cannot legitimately emit
// these reserved codes; their results are rewritten at the application edge.
func ParseToolRejection(status, completion, code string, content []byte) (ToolRejection, bool) {
	if status != string(ErrorDispositionFailed) || completion != "" || !ReservedToolRejectionCode(code) || len(content) == 0 {
		return ToolRejection{}, false
	}
	var failure SanitizedError
	if err := json.Unmarshal(content, &failure); err != nil || failure.Code() != code || failure.Disposition() != ErrorDispositionFailed {
		return ToolRejection{}, false
	}
	switch code {
	case "arguments_invalid":
		if failure.Recovery() != ErrorRecoveryCorrectArguments {
			return ToolRejection{}, false
		}
	case "run_plan_step_unexpected":
		if failure.Recovery() != ErrorRecoveryFollowPlan {
			return ToolRejection{}, false
		}
	case "execution_limit":
		if failure.Recovery() != "" {
			return ToolRejection{}, false
		}
	}
	return ToolRejection{code: code}, true
}

func sanitizedErrorCode(value string) bool {
	if len(value) < 1 || len(value) > 128 || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for index := 1; index < len(value); index++ {
		character := value[index]
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '_' || character == '-' || character == '.' {
			continue
		}
		return false
	}
	return true
}

func sanitizedErrorNames(values []string) bool {
	if len(values) > 8 {
		return false
	}
	for _, value := range values {
		if !stableSnapshotText(value, 64) {
			return false
		}
	}
	return true
}

func stableOptionalSnapshotText(value string, limit int) bool {
	return value == "" || stableSnapshotText(value, limit)
}

func cloneSanitizedErrorIssues(values []SanitizedErrorIssue) []SanitizedErrorIssue {
	if len(values) == 0 {
		return nil
	}
	out := make([]SanitizedErrorIssue, len(values))
	for index, value := range values {
		out[index] = SanitizedErrorIssue{
			Path:       value.Path,
			Keyword:    value.Keyword,
			Properties: append([]string(nil), value.Properties...),
			Expected:   append([]string(nil), value.Expected...),
		}
	}
	return out
}
