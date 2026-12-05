package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

const interactiveAnswerTerminalTool = "domainry_interactive_answer"

type interactiveTerminalRouteBinding struct {
	candidate       agentsdk.RouteCandidate
	contextRecordID string
}

type interactiveTerminalContract struct {
	active      bool
	definitions []agentsdk.ConversationToolDefinition
	compiled    map[string]conversationCompiledTool
	routes      map[string]interactiveTerminalRouteBinding
}

func interactiveTerminalRouteDefinition(candidate agentsdk.RouteCandidate, index int) (string, string) {
	identity := fmt.Sprintf("%q", candidate.TargetKey)
	if candidate.Version != "" {
		identity += fmt.Sprintf(" at version %q", candidate.Version)
	}
	switch candidate.RouteType {
	case agentsdk.AgentRouteTask:
		return fmt.Sprintf("domainry_interactive_route_task_%03d", index),
			"Start authorized durable asynchronous agent task " + identity + ". Use this when the user asks to start, run, launch, or hand off this task, process, or review. The task owns its multi-step execution, retries, cancellation, and any later approval proposal; never replace it with a direct proposal. The host binds route identity; provide only the typed input."
	case agentsdk.AgentRouteWorkflow:
		return fmt.Sprintf("domainry_interactive_route_workflow_%03d", index),
			"Start authorized published workflow " + identity + ". Use this when the user asks to start or run this workflow. This is not an agent task or a one-action proposal. The host binds route identity; provide only the typed input."
	case agentsdk.AgentRouteProposal:
		return fmt.Sprintf("domainry_interactive_route_proposal_%03d", index),
			"Create an authorized draft proposal for the single governed business action " + identity + ". This does not start an agent task or workflow and does not execute or approve the action. Use it only for a direct action proposal; when the user asks to start or run a matching task, choose agent_task instead. The host already binds the action and input schema: never rediscover them through business_catalog. If query_records returned one matching source record with the required fields, submit its actual record_id directly instead of rereading it. Provide only the typed input."
	default:
		return "", ""
	}
}

// interactiveConversationTerminalContract turns the frozen, server-only
// reference payload into model-native tools. The model sees each route schema
// exactly once in the tool catalog; the model-facing context carries only a
// digest that binds it to this payload. Route identity is never copied from
// model text. Recovery rereads the immutable user-message reference.
func interactiveConversationTerminalContract(protocols *conversationToolProtocolRegistry, input agentsdk.ConversationStepRequest, run agentsdk.ConversationRun, payload interactiveConversationReferencePayload) (interactiveTerminalContract, error) {
	projection, active, err := interactiveConversationRequestProjection(input)
	if !active {
		return interactiveTerminalContract{}, nil
	}
	if err != nil || run.Agent == nil ||
		projection.InteractiveOutputContract != compactInteractiveOutputSchema(run.Agent.Profile.InteractiveOutputSchema) ||
		projection.InteractiveOutputSHA256 != interactiveOutputContractDigest(run.Agent.Profile.InteractiveOutputSchema) ||
		projection.RouteContractSHA256 != interactiveRouteContractDigest(payload.Candidates) {
		return interactiveTerminalContract{}, errInteractiveConversationOutputInvalid
	}
	contract := interactiveTerminalContract{active: true, routes: map[string]interactiveTerminalRouteBinding{}}
	answerProperties := map[string]any{
		"message": map[string]any{"type": "string", "minLength": 1},
	}
	answerRequired := []any{"message"}
	if run.Agent.Profile.InteractiveOutputSchema != nil {
		answerProperties["structured"] = cloneTaskMap(run.Agent.Profile.InteractiveOutputSchema)
		answerRequired = append(answerRequired, "structured")
	}
	answerSchema := map[string]any{
		"type": "object", "properties": answerProperties,
		"required": answerRequired, "additionalProperties": false,
	}
	answerDefinition, err := interactiveTerminalDefinition(
		interactiveAnswerTerminalTool,
		"Finish this interactive run with a direct user-facing answer. The message must stand alone as the complete answer and state every requested user-visible result; structured fields supplement it and never replace requested content. Put prose and citations in message. Structured fields are machine outputs: copy requested source values exactly, without labels, explanations, citations, or surrounding text. This terminal control call performs no business effect.",
		answerSchema,
	)
	if err != nil {
		return interactiveTerminalContract{}, err
	}
	contract.definitions = append(contract.definitions, answerDefinition)

	for index, source := range payload.Candidates {
		if source.RouteType == agentsdk.AgentRouteInteractiveQuery {
			// Conversation business reads execute through their ordinary typed tools;
			// an untyped legacy query route would weaken this terminal boundary.
			continue
		}
		if source.RouteType != agentsdk.AgentRouteTask && source.RouteType != agentsdk.AgentRouteWorkflow && source.RouteType != agentsdk.AgentRouteProposal {
			return interactiveTerminalContract{}, errInteractiveConversationOutputInvalid
		}
		candidate := agentsdk.RouteCandidate{
			RouteType: strings.TrimSpace(source.RouteType), TargetKey: strings.TrimSpace(source.TargetKey), Version: strings.TrimSpace(source.Version),
			ObjectKey: strings.TrimSpace(source.ObjectKey), ReadableFields: append([]string(nil), source.ReadableFields...),
			InputSchema: cloneTaskMap(source.InputSchema),
		}
		businessInput := cloneTaskMap(candidate.InputSchema)
		if businessInput == nil {
			businessInput = map[string]any{"type": "object", "additionalProperties": false}
		}
		if candidate.RouteType == agentsdk.AgentRouteProposal {
			if strings.TrimSpace(candidate.ObjectKey) == "" {
				return interactiveTerminalContract{}, errInteractiveConversationOutputInvalid
			}
			properties := map[string]any{"data": businessInput}
			required := []any{"data"}
			if strings.TrimSpace(projection.RecordID) == "" {
				properties["record_id"] = map[string]any{"type": "string", "minLength": 1}
				required = append(required, "record_id")
			}
			businessInput = map[string]any{
				"type": "object", "properties": properties,
				"required": required, "additionalProperties": false,
			}
		}
		terminalSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{"type": "string", "minLength": 1},
				"reason":  map[string]any{"type": "string"},
				"input":   businessInput,
			},
			"required": []any{"message", "input"}, "additionalProperties": false,
		}
		name, description := interactiveTerminalRouteDefinition(candidate, index)
		if name == "" || description == "" {
			return interactiveTerminalContract{}, errInteractiveConversationOutputInvalid
		}
		definition, definitionErr := interactiveTerminalDefinition(name, description, terminalSchema)
		if definitionErr != nil {
			return interactiveTerminalContract{}, definitionErr
		}
		contract.definitions = append(contract.definitions, definition)
		contract.routes[name] = interactiveTerminalRouteBinding{candidate: candidate, contextRecordID: strings.TrimSpace(projection.RecordID)}
	}
	compiled, err := compileConversationTools(protocols, contract.definitions)
	if err != nil {
		return interactiveTerminalContract{}, err
	}
	contract.compiled = compiled
	return contract, nil
}

func (s *conversationExecutionUseCases) interactiveConversationTerminalContract(ctx context.Context, claim persistence.ConversationClaim, input agentsdk.ConversationStepRequest, step int) (interactiveTerminalContract, error) {
	_, active, projectionErr := interactiveConversationRequestProjection(input)
	if !active {
		return interactiveTerminalContract{}, nil
	}
	if projectionErr != nil {
		return interactiveTerminalContract{}, projectionErr
	}
	request, err := s.conversationContextSourceRequest(ctx, claim, "step", step)
	if err != nil {
		return interactiveTerminalContract{}, err
	}
	payload, err := interactiveConversationReferencePayloadFor(request)
	if err != nil {
		return interactiveTerminalContract{}, err
	}
	return interactiveConversationTerminalContract(s.toolProtocols, input, claim.Run, payload)
}

func interactiveTerminalDefinition(key, description string, schema map[string]any) (agentsdk.ConversationToolDefinition, error) {
	input, err := json.Marshal(schema)
	if err != nil {
		return agentsdk.ConversationToolDefinition{}, errInteractiveConversationOutputInvalid
	}
	return agentsdk.ConversationToolDefinition{
		Key: key, Version: "1", Description: description,
		InputSchema: input, OutputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`),
		ActionKey: "agent.interactive.terminal", Effect: "read", Idempotency: "natural",
		TimeoutMillis: 1000, MaxOutputBytes: 1024,
	}, nil
}

func mergeInteractiveTerminalDefinitions(base []agentsdk.ConversationToolDefinition, terminal interactiveTerminalContract) ([]agentsdk.ConversationToolDefinition, error) {
	if !terminal.active {
		return base, nil
	}
	if len(base)+len(terminal.definitions) > 128 {
		return nil, conversationFailure("unavailable", "tool_catalog_invalid")
	}
	seen := make(map[string]bool, len(base)+len(terminal.definitions))
	for _, definition := range base {
		seen[definition.Key] = true
	}
	for _, definition := range terminal.definitions {
		if seen[definition.Key] {
			return nil, conversationFailure("unavailable", "tool_catalog_invalid")
		}
		seen[definition.Key] = true
		base = append(base, definition)
	}
	return base, nil
}

type interactiveTerminalResolution struct {
	seen    bool
	content string
	route   bool
	tool    string
	err     error
}

func (contract interactiveTerminalContract) resolve(calls []agentsdk.ConversationToolCall) interactiveTerminalResolution {
	if !contract.active {
		return interactiveTerminalResolution{}
	}
	terminalCount := 0
	var terminal agentsdk.ConversationToolCall
	for _, call := range calls {
		if _, ok := contract.compiled[call.Name]; ok {
			terminalCount++
			terminal = call
		}
	}
	if terminalCount == 0 {
		return interactiveTerminalResolution{}
	}
	if terminalCount != 1 || len(calls) != 1 {
		return interactiveTerminalResolution{seen: true, err: errors.New("terminal tool must be the only call")}
	}
	compiled := contract.compiled[terminal.Name]
	if err := compiled.validateInput([]byte(terminal.Arguments), 1<<20); err != nil {
		return interactiveTerminalResolution{seen: true, tool: terminal.Name, err: err}
	}
	decoder := json.NewDecoder(bytes.NewBufferString(terminal.Arguments))
	decoder.UseNumber()
	var arguments map[string]any
	if decoder.Decode(&arguments) != nil || arguments == nil {
		return interactiveTerminalResolution{seen: true, tool: terminal.Name, err: errors.New("terminal arguments are invalid")}
	}
	message, _ := arguments["message"].(string)
	if terminal.Name == interactiveAnswerTerminalTool {
		structured, _ := arguments["structured"].(map[string]any)
		content, err := json.Marshal(interactiveConversationEnvelope{Message: message, Structured: structured})
		return interactiveTerminalResolution{seen: true, content: string(content), tool: terminal.Name, err: err}
	}
	binding, ok := contract.routes[terminal.Name]
	if !ok {
		return interactiveTerminalResolution{seen: true, tool: terminal.Name, err: errors.New("terminal route binding is missing")}
	}
	input, _ := arguments["input"].(map[string]any)
	if input == nil {
		return interactiveTerminalResolution{seen: true, tool: terminal.Name, err: errors.New("terminal route input is invalid")}
	}
	routeInput := cloneTaskMap(input)
	if binding.candidate.RouteType == agentsdk.AgentRouteProposal {
		data, _ := input["data"].(map[string]any)
		recordID := binding.contextRecordID
		if recordID == "" {
			recordID, _ = input["record_id"].(string)
			recordID = strings.TrimSpace(recordID)
		}
		routeInput = map[string]any{
			"object_key": binding.candidate.ObjectKey,
			"record_id":  recordID,
			"data":       cloneTaskMap(data),
		}
	}
	reason, _ := arguments["reason"].(string)
	route := &agentsdk.RouteResult{
		RouteType: binding.candidate.RouteType, TargetKey: binding.candidate.TargetKey,
		TargetVersion: binding.candidate.Version, Input: routeInput, Reason: reason,
	}
	content, err := json.Marshal(interactiveConversationEnvelope{Message: message, Route: route})
	return interactiveTerminalResolution{seen: true, content: string(content), route: true, tool: terminal.Name, err: err}
}

func interactiveTerminalFailureMessages(claim persistence.ConversationClaim, step int, calls []agentsdk.ConversationToolCall, cause error) ([]agentsdk.ConversationStepMessage, error) {
	result, err := conversationArgumentFailure(cause)
	if err != nil {
		return nil, err
	}
	messages := make([]agentsdk.ConversationStepMessage, 0, len(calls))
	for _, call := range calls {
		content, contentErr := conversationContextObjectContent(conversationContextObjectSpec{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID,
			IDPrefix: "interactive-terminal-error", Kind: agentharness.ContextKindError, Trust: agentharness.ContextTrustSanitizedError,
			OriginClass: agentharness.ContextOriginSanitizedError,
			Locator:     fmt.Sprintf("interactive-terminal-error:%s:%d:%s", claim.Run.ID, step, call.ID),
			Payload: map[string]any{
				"context_type": "interactive_terminal_error", "status": result.Status,
				"error_code": result.ErrorCode, "content": json.RawMessage(result.Content),
			},
		})
		if contentErr != nil {
			return nil, fmt.Errorf("compile interactive terminal failure: %w", contentErr)
		}
		messages = append(messages, agentsdk.ConversationStepMessage{Role: "tool", ToolCallID: call.ID, Content: content, IsError: true})
	}
	return messages, nil
}
