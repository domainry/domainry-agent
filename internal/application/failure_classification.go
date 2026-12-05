package application

import (
	"context"
	"errors"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

// failureClassFromCause consumes the stable classification produced by an
// external boundary. Application orchestration must never recover lifecycle
// semantics by inspecting an error message or error-code substring.
func failureClassFromCause(cause error, fallback harness.FailureClass) harness.FailureClass {
	if cause == nil {
		return fallback
	}
	var classified interface{ EffectFailure() harness.EffectFailure }
	if errors.As(cause, &classified) {
		failure := classified.EffectFailure()
		if failure.Valid() {
			return failure.Class()
		}
	}
	switch {
	case errors.Is(cause, context.Canceled):
		return harness.FailureClassCanceled
	case errors.Is(cause, context.DeadlineExceeded):
		return harness.FailureClassDeadline
	}
	var coded *agentsdk.Error
	if !errors.As(cause, &coded) {
		return fallback
	}
	if coded.Retryable {
		return harness.FailureClassRetryable
	}
	switch coded.Class {
	case agentsdk.ErrorClassBadRequest, agentsdk.ErrorClassConflict:
		return harness.FailureClassInvalidContract
	case agentsdk.ErrorClassForbidden:
		return harness.FailureClassAuthorization
	case agentsdk.ErrorClassRateLimited, agentsdk.ErrorClassUnavailable:
		return harness.FailureClassRetryable
	case agentsdk.ErrorClassNotFound:
		return harness.FailureClassTerminal
	case agentsdk.ErrorClassInternal:
		return harness.FailureClassInternal
	default:
		return fallback
	}
}
