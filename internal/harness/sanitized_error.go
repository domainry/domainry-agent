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
