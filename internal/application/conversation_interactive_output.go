package application

import (
	"encoding/json"
	"errors"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const interactiveConversationOutputCorrectionPrefix = "HOST INTERACTIVE OUTPUT CORRECTION:"

var errInteractiveConversationOutputInvalid = errors.New("interactive conversation output does not match its contract")

func compileInteractiveConversationOutputSchema(schema map[string]any) (*jsonschema.Schema, json.RawMessage, error) {
	if schema == nil {
		return nil, nil, nil
	}
	raw, err := json.Marshal(schema)
	if err != nil || len(raw) > 16<<10 {
		return nil, nil, errInteractiveConversationOutputInvalid
	}
	compiled, err := execution.CompileSchema(raw)
	if err != nil {
		return nil, nil, errInteractiveConversationOutputInvalid
	}
	return compiled, raw, nil
}

func validateInteractiveConversationOutput(content string, schema *jsonschema.Schema) error {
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
	if err != nil || execution.ValidateJSON(schema, raw) != nil {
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

func interactiveConversationOutputContract(input agentsdk.ConversationStepRequest, run agentsdk.ConversationRun) (*jsonschema.Schema, json.RawMessage, bool, error) {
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
	newline := strings.IndexByte(requestMessage, '\n')
	if newline < 0 || newline+1 >= len(requestMessage) {
		return interactiveConversationContextProjection{}, true, errInteractiveConversationOutputInvalid
	}
	var sourceEnvelope struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal([]byte(requestMessage[newline+1:]), &sourceEnvelope) != nil || len(sourceEnvelope.Content) == 0 {
		return interactiveConversationContextProjection{}, true, errInteractiveConversationOutputInvalid
	}
	var projection interactiveConversationContextProjection
	if json.Unmarshal(sourceEnvelope.Content, &projection) != nil {
		return interactiveConversationContextProjection{}, true, errInteractiveConversationOutputInvalid
	}
	return projection, true, nil
}

func interactiveConversationOutputCorrectionUsed(messages []agentsdk.ConversationStepMessage) bool {
	for _, message := range messages {
		if message.Role == "system" && strings.HasPrefix(strings.TrimSpace(message.Content), interactiveConversationOutputCorrectionPrefix) {
			return true
		}
	}
	return false
}

func interactiveConversationOutputCorrection() agentsdk.ConversationStepMessage {
	return agentsdk.ConversationStepMessage{Role: "system", Content: interactiveConversationOutputCorrectionPrefix +
		" The previous response did not complete the server-owned interactive terminal protocol. No business operation was performed. Call exactly one available domainry_interactive_answer or domainry_interactive_route_* terminal tool now. Obey that tool's JSON Schema. Do not call business tools, add facts, repeat an action or switch to a different route."}
}
