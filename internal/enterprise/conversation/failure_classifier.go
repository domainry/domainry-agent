package conversation

import (
	"context"
	"errors"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

// FailureClassifier is the Enterprise policy for one Conversation terminal
// failure. Adapter-owned typed errors take precedence. Stable product codes
// are an explicit closed mapping for repository-only terminal commits; code
// names and human-readable messages are never pattern matched.
type FailureClassifier struct{}

func NewFailureClassifier() *FailureClassifier { return &FailureClassifier{} }

// CancellationKind projects a classified terminal error into a stable stop
// origin. It uses an exact closed mapping; arbitrary error text never changes
// lifecycle semantics.
func (*FailureClassifier) CancellationKind(class harness.FailureClass, code string) harness.CancellationKind {
	if class == harness.FailureClassDeadline {
		return harness.CancellationKindTimeout
	}
	switch strings.TrimSpace(code) {
	case "run_cancelled":
		return harness.CancellationKindUserRequest
	case "delegation_cancelled":
		return harness.CancellationKindParentCancelled
	default:
		return harness.CancellationKindPolicyAbort
	}
}

func (*FailureClassifier) Classify(cause error, code string) harness.FailureClass {
	if cause != nil {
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
		if errors.As(cause, &coded) {
			if coded.Retryable {
				return harness.FailureClassRetryable
			}
			switch coded.Class {
			case agentsdk.ErrorClassBadRequest, agentsdk.ErrorClassConflict:
				return harness.FailureClassInvalidContract
			case agentsdk.ErrorClassForbidden:
				return harness.FailureClassAuthorization
			case agentsdk.ErrorClassUnavailable, agentsdk.ErrorClassRateLimited:
				return harness.FailureClassRetryable
			case agentsdk.ErrorClassInternal:
				return harness.FailureClassInternal
			case agentsdk.ErrorClassNotFound:
				return harness.FailureClassTerminal
			}
		}
	}
	switch strings.TrimSpace(code) {
	case "run_cancelled", "delegation_cancelled", "run_interrupted", "execution_interrupted":
		return harness.FailureClassCanceled
	case "provider_timeout", "run_plan_timeout", "execution_timeout", "tool_timeout", "coding_timeout":
		return harness.FailureClassDeadline
	case "execution_access_denied", "execution_authorization_unavailable", "collaboration_access_denied", "collaboration_authorization_unavailable",
		"agent_model_policy_denied", "tool_access_denied", "interaction_access_denied", "attachment_access_denied", "provider_access_denied", "tool_not_authorized":
		return harness.FailureClassAuthorization
	case "response_invalid", "interactive_output_schema_invalid", "interactive_output_invalid", "source_reference_invalid", "agent_snapshot_invalid",
		"agent_model_capabilities_invalid", "tool_catalog_invalid", "tool_result_invalid", "run_plan_model_invalid", "run_plan_invalid", "run_plan_input_invalid",
		"execution_reference_invalid", "result_reference_invalid", "attachment_content_mismatch", "message_image_reference_invalid", "provider_request_invalid":
		return harness.FailureClassInvalidContract
	case "provider_rate_limited", "provider_network", "provider_unavailable", "agent_model_unavailable", "agent_model_capacity_unavailable",
		"tool_unavailable", "tool_availability_failed", "source_access_unavailable", "source_read_unavailable", "dependency_source_unavailable",
		"attachments_unavailable", "message_image_source_unavailable", "interaction_unavailable", "execution_read_unavailable", "result_read_unavailable":
		return harness.FailureClassRetryable
	default:
		return harness.FailureClassTerminal
	}
}
