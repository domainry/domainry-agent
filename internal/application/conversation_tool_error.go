package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-foundation/logging"
)

func sanitizeExternalConversationToolResult(ctx context.Context, result agentsdk.ConversationToolResult) (agentsdk.ConversationToolResult, error) {
	if result.Status != string(agentharness.ErrorDispositionFailed) && result.Status != string(agentharness.ErrorDispositionUncertain) {
		return result, nil
	}
	disposition := agentharness.ErrorDisposition(result.Status)
	code := strings.ToLower(strings.TrimSpace(result.ErrorCode))
	fallback := "tool_failed"
	if disposition == agentharness.ErrorDispositionUncertain {
		fallback = "external_result_unknown"
	}
	if agentharness.ReservedToolRejectionCode(code) {
		// These codes prove that the Harness refused a model proposal before
		// execution. Accepting one from a Tool owner would let an executed Tool
		// masquerade as a zero-cost server rejection in evaluation evidence.
		contractErr := fmt.Errorf("external Tool result used a reserved Harness rejection code")
		logging.RecordFailure(ctx, "agent_tool_error_contract_invalid", contractErr, logging.Failure{Stage: "tool_error_sanitization", Dependency: "tool_host"})
		code = fallback
	}
	failure, err := agentharness.NewSanitizedError(agentharness.SanitizedErrorSpec{Code: code, Disposition: disposition})
	if err != nil {
		// The provider-owned code is deliberately not included in the diagnostic.
		// It may contain response text, credentials or an injection payload.
		logging.RecordFailure(ctx, "agent_tool_error_contract_invalid", err, logging.Failure{Stage: "tool_error_sanitization", Dependency: "tool_host"})
		failure, err = agentharness.NewSanitizedError(agentharness.SanitizedErrorSpec{Code: fallback, Disposition: disposition})
		if err != nil {
			return agentsdk.ConversationToolResult{}, fmt.Errorf("create fallback tool error: %w", err)
		}
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("encode sanitized tool error: %w", err)
	}
	// Error responses expose only a bounded server-validated disposition and
	// code. Provider content, resource IDs, citations and completion claims stay
	// outside the model/browser projection and cannot become instructions.
	return agentsdk.ConversationToolResult{Status: string(failure.Disposition()), ErrorCode: failure.Code(), Content: raw}, nil
}

func conversationToolErrorPayload(result agentsdk.ConversationToolResult) (agentharness.SanitizedError, error) {
	disposition := agentharness.ErrorDisposition(result.Status)
	if result.ErrorCode == "arguments_invalid" || result.ErrorCode == "run_plan_step_unexpected" {
		var feedback agentharness.SanitizedError
		if err := json.Unmarshal(result.Content, &feedback); err != nil {
			return agentharness.SanitizedError{}, fmt.Errorf("decode correctable tool result: %w", err)
		}
		recovery := agentharness.ErrorRecoveryCorrectArguments
		if result.ErrorCode == "run_plan_step_unexpected" {
			recovery = agentharness.ErrorRecoveryFollowPlan
		}
		if feedback.Code() != result.ErrorCode || feedback.Disposition() != disposition || feedback.Recovery() != recovery {
			return agentharness.SanitizedError{}, fmt.Errorf("correctable tool result: %w", agentharness.ErrSanitizedErrorInvalid)
		}
		return feedback, nil
	}
	failure, err := agentharness.NewSanitizedError(agentharness.SanitizedErrorSpec{Code: result.ErrorCode, Disposition: disposition})
	if err != nil {
		return agentharness.SanitizedError{}, fmt.Errorf("project tool error: %w", err)
	}
	return failure, nil
}

func conversationToolErrorProjection(result agentsdk.ConversationToolResult) (agentsdk.ConversationToolResult, error) {
	if result.Status != string(agentharness.ErrorDispositionFailed) && result.Status != string(agentharness.ErrorDispositionUncertain) {
		return result, nil
	}
	failure, err := conversationToolErrorPayload(result)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("encode projected tool error: %w", err)
	}
	return agentsdk.ConversationToolResult{Status: result.Status, ErrorCode: failure.Code(), Content: raw}, nil
}

func conversationToolContextEnvelope(
	claim persistence.ConversationClaim,
	step int,
	callID string,
	reference *agentsdk.ConversationResultReference,
	kind agentharness.ContextKind,
	trust agentharness.ContextTrust,
	originClass agentharness.ContextOriginClass,
	payload any,
) (agentharness.ContextObjectEnvelope, error) {
	if reference == nil {
		return agentharness.ContextObjectEnvelope{}, errors.New("tool result reference is required")
	}
	receiptDigest := agentharness.Digest(reference.SHA256)
	if !receiptDigest.Valid() {
		return agentharness.ContextObjectEnvelope{}, errors.New("tool result reference digest is invalid")
	}
	identity := agentharness.NewDigest([]byte(claim.Run.ConversationID + "\x00" + claim.Run.ID + "\x00" + fmt.Sprint(step) + "\x00" + callID + "\x00" + reference.SHA256))
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID:    agentharness.FragmentID("tool-result-" + string(identity)[:32]),
		Kind:  kind,
		Trust: trust,
		Origin: agentharness.ContextOrigin{
			Class:    originClass,
			Locator:  "tool-result:" + string(identity),
			Revision: reference.SHA256,
			Digest:   receiptDigest,
		},
		ScopeDigest: agentharness.NewDigest([]byte(claim.Authority.TenantID + "\x00" + claim.Run.ConversationID + "\x00" + claim.Run.ID)),
	}, payload)
	if err != nil {
		return agentharness.ContextObjectEnvelope{}, fmt.Errorf("freeze tool result context: %w", err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		return agentharness.ContextObjectEnvelope{}, fmt.Errorf("create tool result envelope: %w", err)
	}
	return envelope, nil
}

func conversationToolStepMessage(
	claim persistence.ConversationClaim,
	step int,
	call agentsdk.ConversationToolCall,
	result agentsdk.ConversationToolResult,
	reference *agentsdk.ConversationResultReference,
) (agentsdk.ConversationStepMessage, error) {
	projected := result
	kind, trust, originClass := agentharness.ContextKindData, agentharness.ContextTrustUntrustedData, agentharness.ContextOriginToolOutput
	if result.Status == string(agentharness.ErrorDispositionFailed) || result.Status == string(agentharness.ErrorDispositionUncertain) {
		var err error
		projected, err = conversationToolErrorProjection(result)
		if err != nil {
			return agentsdk.ConversationStepMessage{}, err
		}
		kind, trust, originClass = agentharness.ContextKindError, agentharness.ContextTrustSanitizedError, agentharness.ContextOriginSanitizedError
	}
	envelope, err := conversationToolContextEnvelope(claim, step, call.ID, reference, kind, trust, originClass, struct {
		agentsdk.ConversationToolResult
		Reference *agentsdk.ConversationResultReference `json:"reference"`
	}{ConversationToolResult: projected, Reference: reference})
	if err != nil {
		return agentsdk.ConversationStepMessage{}, err
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return agentsdk.ConversationStepMessage{}, fmt.Errorf("encode tool result context: %w", err)
	}
	isError := projected.Status == string(agentharness.ErrorDispositionFailed) || projected.Status == string(agentharness.ErrorDispositionUncertain)
	return agentsdk.ConversationStepMessage{Role: "tool", ToolCallID: call.ID, Content: string(raw), IsError: isError, ResultReference: reference}, nil
}
