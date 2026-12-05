package application

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

const interactiveConversationOutputCorrectionPrefix = "HOST INTERACTIVE OUTPUT CORRECTION:"

var errInteractiveConversationOutputInvalid = errors.New("interactive conversation output does not match its contract")

func compileInteractiveConversationOutputSchema(schema map[string]any) (*execution.JSONContract, json.RawMessage, error) {
	if schema == nil {
		return nil, nil, nil
	}
	raw, err := json.Marshal(schema)
	if err != nil || len(raw) > 16<<10 {
		return nil, nil, errInteractiveConversationOutputInvalid
	}
	compiled, err := execution.CompileJSONContract(raw)
	if err != nil {
		return nil, nil, errInteractiveConversationOutputInvalid
	}
	return compiled, compiled.CanonicalSchema(), nil
}

func validateInteractiveConversationOutput(content string, schema *execution.JSONContract) error {
	envelope, ok := decodeInteractiveConversationEnvelope(content)
	if !ok {
		return errInteractiveConversationOutputInvalid
	}
	// Route payloads are checked against the selected route's own typed contract
	// by InteractiveExecutionService. This schema governs direct answers only.
	if envelope.Route != nil || schema == nil {
		return nil
	}
	if envelope.Structured == nil {
		return errInteractiveConversationOutputInvalid
	}
	raw, err := json.Marshal(envelope.Structured)
	if err != nil || schema.Validate(raw, 1<<20) != nil {
		return errInteractiveConversationOutputInvalid
	}
	return nil
}

// interactiveConversationRouteResponse identifies a routing decision only
// inside the server-owned interactive protocol. Route messages describe a
// requested handoff; they are not direct source-backed answers and their
// target/input are reauthorized by InteractiveExecutionService.
func interactiveConversationRouteResponse(input agentsdk.ConversationStepRequest, content string) bool {
	if input.Context == nil {
		return false
	}
	active := false
	for _, source := range input.Context.Sources {
		if strings.TrimSpace(source.Key) == interactiveConversationProtocolSourceKey {
			active = true
			break
		}
	}
	if !active {
		return false
	}
	envelope, ok := decodeInteractiveConversationEnvelope(content)
	return ok && envelope.Route != nil
}

func interactiveConversationOutputContract(input agentsdk.ConversationStepRequest, run agentsdk.ConversationRun) (*execution.JSONContract, json.RawMessage, bool, error) {
	projection, active, err := interactiveConversationRequestProjection(input)
	if !active {
		return nil, nil, false, nil
	}
	if err != nil || run.Agent == nil {
		return nil, nil, true, errInteractiveConversationOutputInvalid
	}
	if projection.InteractiveOutputContract != compactInteractiveOutputSchema(run.Agent.Profile.InteractiveOutputSchema) {
		return nil, nil, true, errInteractiveConversationOutputInvalid
	}
	if run.Agent.Profile.InteractiveOutputSchema == nil {
		return nil, nil, false, nil
	}
	compiled, raw, err := compileInteractiveConversationOutputSchema(run.Agent.Profile.InteractiveOutputSchema)
	if err == nil && projection.InteractiveOutputSHA256 != compiled.Digest() {
		return nil, nil, true, errInteractiveConversationOutputInvalid
	}
	return compiled, raw, true, err
}

func interactiveConversationRequestProjection(input agentsdk.ConversationStepRequest) (interactiveConversationContextProjection, bool, error) {
	if input.Context == nil {
		return interactiveConversationContextProjection{}, false, nil
	}
	active, requestMessage := false, ""
	for _, source := range input.Context.Sources {
		if strings.TrimSpace(source.Key) == interactiveConversationProtocolSourceKey {
			active = true
		}
		if strings.TrimSpace(source.Key) == interactiveConversationRequestSourceKey && source.MessageIndex >= 0 && source.MessageIndex < len(input.Messages) {
			message := input.Messages[source.MessageIndex]
			if strings.TrimSpace(message.ContextSourceKey) == interactiveConversationRequestSourceKey {
				requestMessage = message.Content
			}
		}
	}
	if !active {
		return interactiveConversationContextProjection{}, false, nil
	}
	if requestMessage == "" {
		return interactiveConversationContextProjection{}, true, errInteractiveConversationOutputInvalid
	}
	var fragment agentharness.ContextFragment
	if err := json.Unmarshal([]byte(requestMessage), &fragment); err != nil {
		return interactiveConversationContextProjection{}, true, fmt.Errorf("%w: decode context fragment: %w", errInteractiveConversationOutputInvalid, err)
	}
	if fragment.Trust() != agentharness.ContextTrustUntrustedData || fragment.Kind() != agentharness.ContextKindData {
		return interactiveConversationContextProjection{}, true, errInteractiveConversationOutputInvalid
	}
	var sourceEnvelope struct {
		Key     string          `json:"key"`
		Kind    string          `json:"kind"`
		Scope   string          `json:"scope"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(fragment.Payload().Payload(), &sourceEnvelope); err != nil {
		return interactiveConversationContextProjection{}, true, fmt.Errorf("%w: decode context payload: %w", errInteractiveConversationOutputInvalid, err)
	}
	if sourceEnvelope.Key != interactiveConversationRequestSourceKey || sourceEnvelope.Kind != agentsdk.ConversationContextKindHostData || sourceEnvelope.Scope != agentsdk.ConversationContextScopeConversation || len(sourceEnvelope.Content) == 0 {
		return interactiveConversationContextProjection{}, true, errInteractiveConversationOutputInvalid
	}
	var projection interactiveConversationContextProjection
	if err := json.Unmarshal(sourceEnvelope.Content, &projection); err != nil {
		return interactiveConversationContextProjection{}, true, fmt.Errorf("%w: decode interactive projection: %w", errInteractiveConversationOutputInvalid, err)
	}
	return projection, true, nil
}

const interactiveConversationOutputCorrectionContextType = "interactive_output_correction"

func interactiveConversationOutputCorrectionUsed(messages []agentsdk.ConversationStepMessage) bool {
	for _, message := range messages {
		if message.Role == agentharness.ContextControlRole {
			contextType, ok := conversationContextObjectType(message.Content)
			if ok && contextType == interactiveConversationOutputCorrectionContextType {
				return true
			}
		}
	}
	return false
}

func interactiveConversationOutputCorrection(claim persistence.ConversationClaim, step int) (agentsdk.ConversationStepMessage, error) {
	instruction := interactiveConversationOutputCorrectionPrefix +
		" The previous response did not complete the server-owned interactive terminal protocol. No business operation was performed. Call exactly one available domainry_interactive_answer or domainry_interactive_route_* terminal tool now. Obey that tool's JSON Schema. Do not call business tools, add facts, repeat an action or switch to a different route."
	return conversationContextPolicyStepMessage(conversationContextObjectSpec{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID,
		IDPrefix: "interactive-output-correction", Kind: agentharness.ContextKindPolicy, Trust: agentharness.ContextTrustPolicyInstruction,
		OriginClass: agentharness.ContextOriginCodePolicy,
		Locator:     fmt.Sprintf("interactive-output-correction:%s:%d", claim.Run.ID, step),
		Revision:    "v1",
		Payload: map[string]any{
			"context_type": interactiveConversationOutputCorrectionContextType,
			"error_code":   "interactive_output_invalid",
			"instruction":  instruction,
		},
	})
}
