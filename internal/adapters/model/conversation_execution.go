package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var conversationFunctionName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func (m *ConversationModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	// The credential and HTTP client are deliberately excluded. Credential
	// rotation does not change the meaning of an already frozen model step.
	capabilities := m.ConversationModelCapabilities()
	parts := []string{
		m.config.Provider, m.config.Protocol, m.config.URL, m.config.Model,
		strconv.Itoa(m.config.MaxOutputTokens), strconv.Itoa(capabilities.ContextTokenLimit),
		strconv.FormatBool(capabilities.ImageInput), strconv.FormatBool(capabilities.StructuredOutput),
		strconv.FormatBool(capabilities.ProtocolContinuation), m.config.DefaultReasoningEffort,
		m.config.NoToolReasoningEffort, strconv.Itoa(m.config.NoToolMaxOutputTokens), m.config.ToolChoiceMode,
		m.config.ChatMaxOutputTokensField, "conversation-step-v9",
	}
	parts = append(parts, capabilities.ReasoningEfforts...)
	var identity strings.Builder
	for _, part := range parts {
		identity.WriteString(strconv.Itoa(len(part)))
		identity.WriteByte(':')
		identity.WriteString(part)
	}
	fingerprint := sha256.Sum256([]byte(identity.String()))
	return agentsdk.ConversationModelIdentity{Provider: m.config.Provider, Protocol: m.config.Protocol, Model: m.config.Model, Fingerprint: hex.EncodeToString(fingerprint[:])}
}

// ConversationModelRequiredToolChoice reports whether this concrete provider
// contract can enforce a non-auto Tool choice. The application uses it only to
// decide whether RequireToolCall is representable on the wire; authorization
// and execution remain independent server-side boundaries.
func (m *ConversationModel) ConversationModelRequiredToolChoice() bool {
	return m != nil && m.config.ToolChoiceMode != ConversationToolChoiceAuto
}

// ConversationModelExternalEndpointSHA256 attests that this concrete model
// boundary is backed by the configured HTTP transport. Evaluation evidence can
// bind the endpoint without persisting the URL or any credential.
func (m *ConversationModel) ConversationModelExternalEndpointSHA256() string {
	digest := sha256.Sum256([]byte(m.config.URL))
	return hex.EncodeToString(digest[:])
}

// ConversationModelChatMaxOutputTokensField attests the exact output-budget
// field encoded on chat-completions requests. Gateways are transparent, so the
// field is a model capability rather than a property inferred from transport.
func (m *ConversationModel) ConversationModelChatMaxOutputTokensField() string {
	if m == nil || m.config.Protocol != ConversationProtocolChat {
		return ""
	}
	return m.config.ChatMaxOutputTokensField
}

func (m *ConversationModel) applyChatMaxOutputTokens(payload map[string]any, maxOutputTokens int) error {
	if m == nil || payload == nil || maxOutputTokens < 1 ||
		(m.config.ChatMaxOutputTokensField != ConversationChatMaxTokens && m.config.ChatMaxOutputTokensField != ConversationChatMaxCompletion) {
		return fmt.Errorf("chat max output tokens capability is unavailable")
	}
	payload[m.config.ChatMaxOutputTokensField] = maxOutputTokens
	return nil
}

func (m *ConversationModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{
		ContextTokenLimit: m.config.ContextTokenLimit, ImageInput: m.config.ImageInput,
		StructuredOutput: m.config.StructuredOutput, ProtocolContinuation: !m.config.DisableProtocolContinuation,
		ReasoningEfforts: append([]string(nil), m.config.ReasoningEfforts...),
	}
}

func (m *ConversationModel) ConversationModelDefaultReasoningEffort() string {
	return m.config.DefaultReasoningEffort
}

// ConversationModelNoToolReasoningEffort and
// ConversationModelNoToolMaxOutputTokens expose an optional, identity-bound
// step policy to the Application. The Adapter never applies these values on
// its own: the selected values must be frozen in ConversationStepRequest so
// recovery, accounting and Provider evidence all observe the same contract.
func (m *ConversationModel) ConversationModelNoToolReasoningEffort() string {
	return m.config.NoToolReasoningEffort
}

func (m *ConversationModel) ConversationModelNoToolMaxOutputTokens() int {
	return m.config.NoToolMaxOutputTokens
}

func validReasoningEffort(value string) bool {
	if value == "" || len(value) > 32 {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (m *ConversationModel) supportsReasoningEffort(value string) bool {
	if value == "" {
		value = m.config.DefaultReasoningEffort
	}
	return value == "" || slices.Contains(m.config.ReasoningEfforts, value)
}

func (m *ConversationModel) compatibleCapabilities(value agentsdk.ConversationModelCapabilities) bool {
	if emptyConversationCapabilities(value) {
		return true
	}
	want, got := m.ConversationModelCapabilities(), value
	return want.ContextTokenLimit == got.ContextTokenLimit && want.ImageInput == got.ImageInput && want.StructuredOutput == got.StructuredOutput && want.ProtocolContinuation == got.ProtocolContinuation && slices.Equal(want.ReasoningEfforts, got.ReasoningEfforts)
}

func emptyConversationCapabilities(value agentsdk.ConversationModelCapabilities) bool {
	return value.ContextTokenLimit == 0 && !value.ImageInput && !value.StructuredOutput && !value.ProtocolContinuation && len(value.ReasoningEfforts) == 0
}

func (m *ConversationModel) applyReasoning(payload map[string]any, requested string) {
	if requested == "" {
		requested = m.config.DefaultReasoningEffort
	}
	if requested == "" {
		return
	}
	switch m.config.Protocol {
	case ConversationProtocolChat:
		payload["reasoning_effort"] = requested
	case ConversationProtocolMessages:
		payload["output_config"] = map[string]any{"effort": requested}
	case ConversationProtocolResponses:
		payload["reasoning"] = map[string]any{"effort": requested}
	}
}

func (m *ConversationModel) ConversationModelMaxOutputTokens() int {
	return m.config.MaxOutputTokens
}

func (m *ConversationModel) ConversationStepInputBytes(in agentsdk.ConversationStepRequest) (int, error) {
	estimate, err := m.EstimateConversationStepInputTokens(in)
	return estimate.SerializedBytes(), err
}

// Uses the actual protocol encoder; source proofs, output schemas and policy
// fields omitted by that encoder remain available in the execution snapshot.
func ConversationStepInputBytes(config ConversationModelConfig, in agentsdk.ConversationStepRequest) (int, error) {
	if config.Protocol != ConversationProtocolChat && config.Protocol != ConversationProtocolMessages && config.Protocol != ConversationProtocolResponses {
		return 0, fmt.Errorf("unknown conversation protocol")
	}
	payload, err := (&ConversationModel{config: config}).stepPayloadForSizing(in)
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(payload)
	return len(raw), err
}

func (m *ConversationModel) EstimateConversationInputTokens(in agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	if (in.ModelIdentity.Fingerprint != "" && in.ModelIdentity != m.ConversationModelIdentity()) || !m.compatibleCapabilities(in.ModelCapabilities) || !m.supportsReasoningEffort(in.ReasoningEffort) {
		return harnessports.TokenEstimate{}, &agentsdk.Error{Class: "conflict", Code: "agent.conversation.model_changed"}
	}
	payload, err := m.conversationPayloadForSizing(in)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return conservativePayloadTokenEstimate(payload)
}

func (m *ConversationModel) EstimateConversationStepInputTokens(in agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	if in.ModelIdentity != m.ConversationModelIdentity() || !m.compatibleCapabilities(in.ModelCapabilities) || !m.supportsReasoningEffort(in.ReasoningEffort) {
		return harnessports.TokenEstimate{}, &agentsdk.Error{Class: "conflict", Code: "agent.conversation.model_changed"}
	}
	payload, err := m.stepPayloadForSizing(in)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return conservativePayloadTokenEstimate(payload)
}

func conservativePayloadTokenEstimate(payload map[string]any) (harnessports.TokenEstimate, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return harnessports.TokenEstimate{}, fmt.Errorf("encode model payload for token estimate: %w", err)
	}
	// Without a local provider tokenizer, UTF-8/JSON payload bytes are a strict
	// upper bound: no tokenizer can emit more tokens than the non-empty byte
	// sequences it consumes. This intentionally over-reserves base64 images and
	// files instead of guessing a provider-specific image-token formula.
	estimate, err := harnessports.NewTokenEstimate(len(raw), len(raw), false)
	if err != nil {
		return harnessports.TokenEstimate{}, fmt.Errorf("compile model token estimate: %w", err)
	}
	return estimate, nil
}

func (m *ConversationModel) StreamConversationStep(ctx context.Context, in agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (_ agentsdk.ConversationStepResult, returnErr error) {
	if emit == nil {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("model step callback required")
	}
	if in.ModelIdentity != m.ConversationModelIdentity() || !m.compatibleCapabilities(in.ModelCapabilities) || !m.supportsReasoningEffort(in.ReasoningEffort) {
		return agentsdk.ConversationStepResult{}, &agentsdk.Error{Class: "conflict", Code: "agent.conversation.model_changed"}
	}
	payload, strictTool, err := m.prepareStepPayload(in, false)
	if err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	// Strict Chat Tool steps have no user-visible text to stream. Reading one
	// bounded JSON response avoids exposing partially assembled provider call
	// identities to the durable preview while preserving the same exact native
	// tool_choice, server-side schema validation and callback error boundary.
	if strictTool != nil {
		return m.completeStrictChatStep(ctx, in, payload, strictTool, emit)
	}
	resp, err := m.sendConversationPayload(ctx, payload, in.IdempotencyKey, in.ConversationID, true)
	if err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, conversationNetworkError(fmt.Errorf("close model stream response: %w", closeErr)))
		}
	}()
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || kind != "text/event-stream" {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("model step did not return SSE")
	}
	var callbackErr error
	emitEvent := func(event agentsdk.ConversationModelEvent) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		callbackErr = emit(event)
		return callbackErr
	}
	state := newExecutionStream(in, emitEvent)
	if strictTool != nil {
		state.deferText = true
	}
	err = readConversationSSE(ctx, resp.Body, func(event string, raw []byte) (bool, error) {
		switch m.config.Protocol {
		case ConversationProtocolChat:
			return state.chat(event, raw)
		case ConversationProtocolMessages:
			return state.messages(event, raw)
		default:
			return state.responses(event, raw)
		}
	})
	if err != nil {
		if callbackErr == nil && ctx.Err() == nil {
			err = conversationProtocolError(err)
		}
		priceErr := m.priceUsage(state.usage, false)
		budgetErr := conversationOutputBudgetError(state.usage, m.stepMaxOutputTokens(in))
		return agentsdk.ConversationStepResult{}, withConversationFailureUsage(errors.Join(budgetErr, err, priceErr), state.usage)
	}
	result, err := state.result(m.config.Protocol)
	if err == nil {
		priceErr := m.priceUsage(result.Usage, true)
		if priceErr != nil {
			priceErr = fmt.Errorf("price streamed Conversation step usage: %w", priceErr)
		}
		budgetErr := conversationOutputBudgetError(result.Usage, m.stepMaxOutputTokens(in))
		if budgetErr != nil {
			err = errors.Join(budgetErr, priceErr)
		}
		if err == nil && strictTool != nil {
			err = strictTool.validate(in, result)
			if err != nil {
				if callbackErr == nil {
					err = conversationProtocolError(fmt.Errorf("validate strict Tool response: %w", err))
				}
				err = withConversationFailureUsage(errors.Join(err, priceErr), result.Usage)
			}
		}
		if err == nil && in.RequireToolCall && m.ConversationModelRequiredToolChoice() && (result.FinishReason != "tool_calls" || len(result.Message.ToolCalls) == 0) {
			protocolErr := conversationProtocolViolation("provider_tool_required_ignored", fmt.Errorf("provider ignored required Tool choice"))
			err = withConversationFailureUsage(errors.Join(protocolErr, priceErr), result.Usage)
		} else if err == nil {
			err = priceErr
		}
	}
	if err == nil && m.config.DisableProtocolContinuation {
		result.Message.ProviderState = nil
	}
	return result, err
}

type conversationBlockingChatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func decodeStrictChatStep(raw []byte) (agentsdk.ConversationStepResult, error) {
	var envelope chatEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil || presentJSON(envelope.Error) || len(envelope.Choices) != 1 || envelope.Choices[0].Index != 0 || envelope.Choices[0].Message.Role != "assistant" {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("incomplete strict Tool chat response")
	}
	choice := envelope.Choices[0]
	result := agentsdk.ConversationStepResult{
		Message:      agentsdk.ConversationStepMessage{Role: "assistant", Content: choice.Message.Content + choice.Message.Refusal},
		FinishReason: choice.FinishReason, Model: envelope.Model, Usage: envelope.Usage,
	}
	if choice.FinishReason == "length" || choice.FinishReason == "max_tokens" {
		return result, conversationOutputTruncated(envelope.Usage)
	}
	if choice.FinishReason != "stop" && choice.FinishReason != "tool_calls" {
		return result, fmt.Errorf("unsupported strict Tool chat finish")
	}
	if presentJSON(choice.Message.FunctionCall) {
		return result, conversationProtocolViolation("provider_tool_call_shape_invalid", errors.New("strict Tool response used legacy function_call"))
	}
	result.Message.ToolCalls = make([]agentsdk.ConversationToolCall, len(choice.Message.ToolCalls))
	for index, rawCall := range choice.Message.ToolCalls {
		var call conversationBlockingChatToolCall
		if err := json.Unmarshal(rawCall, &call); err != nil || call.Type != "" && call.Type != "function" {
			return result, conversationProtocolViolation("provider_tool_call_shape_invalid", fmt.Errorf("strict Tool response call %d has invalid shape", index))
		}
		result.Message.ToolCalls[index] = agentsdk.ConversationToolCall{ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments}
	}
	reasoning := map[string]string{}
	if choice.Message.ReasoningContent != "" {
		reasoning["reasoning_content"] = choice.Message.ReasoningContent
	}
	if choice.Message.Reasoning != "" {
		reasoning["reasoning"] = choice.Message.Reasoning
	}
	if len(reasoning) > 0 {
		state, err := json.Marshal(reasoning)
		if err != nil {
			return result, fmt.Errorf("encode strict Tool provider continuation: %w", err)
		}
		result.Message.ProviderState = state
	}
	return result, nil
}

func (m *ConversationModel) completeStrictChatStep(ctx context.Context, in agentsdk.ConversationStepRequest, payload map[string]any, contract *conversationStrictToolContract, emit func(agentsdk.ConversationModelEvent) error) (_ agentsdk.ConversationStepResult, returnErr error) {
	payload["stream"] = false
	delete(payload, "stream_options")
	resp, err := m.sendConversationPayload(ctx, payload, in.IdempotencyKey, in.ConversationID, false)
	if err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, conversationNetworkError(fmt.Errorf("close strict Tool response: %w", closeErr)))
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return agentsdk.ConversationStepResult{}, conversationNetworkError(fmt.Errorf("read strict Tool response: %w", err))
	}
	if len(raw) > maxResponseBytes || !utf8.Valid(raw) {
		return agentsdk.ConversationStepResult{}, conversationProtocolError(fmt.Errorf("invalid strict Tool response size or encoding"))
	}
	result, decodeErr := decodeStrictChatStep(raw)
	if decodeErr != nil {
		priceErr := m.priceUsage(result.Usage, false)
		budgetErr := conversationOutputBudgetError(result.Usage, m.stepMaxOutputTokens(in))
		return result, withConversationFailureUsage(errors.Join(budgetErr, conversationProtocolError(decodeErr), priceErr), result.Usage)
	}
	priceErr := m.priceUsage(result.Usage, true)
	if priceErr != nil {
		priceErr = fmt.Errorf("price strict Tool response usage: %w", priceErr)
	}
	budgetErr := conversationOutputBudgetError(result.Usage, m.stepMaxOutputTokens(in))
	if err = errors.Join(budgetErr, priceErr); err != nil {
		return result, withConversationFailureUsage(err, result.Usage)
	}
	if err = contract.validate(in, result); err != nil {
		return result, withConversationFailureUsage(errors.Join(conversationProtocolError(fmt.Errorf("validate strict Tool response: %w", err)), priceErr), result.Usage)
	}
	for index, call := range result.Message.ToolCalls {
		if err = emit(agentsdk.ConversationModelEvent{Type: "tool.started", Index: index, CallID: call.ID, Name: call.Name}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
		if call.Arguments != "" {
			if err = emit(agentsdk.ConversationModelEvent{Type: "tool.arguments.delta", Index: index, CallID: call.ID, Name: call.Name, Delta: call.Arguments}); err != nil {
				return agentsdk.ConversationStepResult{}, err
			}
		}
	}
	if m.config.DisableProtocolContinuation {
		result.Message.ProviderState = nil
	}
	return result, nil
}

// conversationStrictToolContract owns the single native function-call wire
// contract used by providers that advertise strict structured output. It does
// not synthesize calls from assistant text: authorization, execution and
// replay must all observe the Provider's original call identity.
type conversationStrictToolContract struct {
	definition agentsdk.ConversationToolDefinition
	contract   *execution.JSONContract
}

func (contract *conversationStrictToolContract) chatInstruction() string {
	if contract == nil {
		return ""
	}
	return "Call required host Tool " + contract.definition.Key +
		" exactly once as a native function call. Its arguments must match the declared JSON Schema. Return no prose, Markdown, wrapper, or assistant content."
}

func (contract *conversationStrictToolContract) injectChatInstruction(items []any) []any {
	if contract == nil {
		return items
	}
	index := 0
	for index < len(items) {
		item, ok := items[index].(map[string]any)
		if !ok || item["role"] != "system" {
			break
		}
		index++
	}
	return slices.Insert(items, index, any(map[string]any{"role": "system", "content": contract.chatInstruction()}))
}

func (m *ConversationModel) strictToolContract(in agentsdk.ConversationStepRequest) (*conversationStrictToolContract, error) {
	if m == nil || m.config.ToolChoiceMode != ConversationToolChoiceStrictExact || !in.RequireToolCall {
		return nil, nil
	}
	if m.config.Protocol != ConversationProtocolChat || !m.config.StructuredOutput {
		return nil, fmt.Errorf("strict exact Tool choice is unavailable")
	}
	if len(in.Tools) != 1 {
		return nil, fmt.Errorf("strict exact Tool choice requires exactly one Tool: got=%d", len(in.Tools))
	}
	contract, err := execution.CompileJSONContract(in.Tools[0].InputSchema)
	if err != nil {
		return nil, fmt.Errorf("compile strict Tool JSON contract: %w", err)
	}
	return &conversationStrictToolContract{definition: in.Tools[0], contract: contract}, nil
}

func (contract *conversationStrictToolContract) validate(in agentsdk.ConversationStepRequest, result agentsdk.ConversationStepResult) error {
	if contract == nil || contract.contract == nil {
		return fmt.Errorf("strict Tool response validator is unavailable")
	}
	contentBytes := len(strings.TrimSpace(result.Message.Content))
	if result.FinishReason != "tool_calls" {
		return conversationProtocolViolation("provider_tool_finish_invalid", fmt.Errorf("strict Tool response invalid: reason=finish finish=%q calls=%d content_bytes=%d", result.FinishReason, len(result.Message.ToolCalls), contentBytes))
	}
	if len(result.Message.ToolCalls) != 1 {
		return conversationProtocolViolation("provider_tool_call_count_invalid", fmt.Errorf("strict Tool response invalid: reason=call_count finish=%q calls=%d content_bytes=%d", result.FinishReason, len(result.Message.ToolCalls), contentBytes))
	}
	call := result.Message.ToolCalls[0]
	if call.Name != contract.definition.Key {
		return conversationProtocolViolation("provider_tool_name_invalid", fmt.Errorf("strict Tool response invalid: reason=tool_name finish=%q calls=1 content_bytes=%d", result.FinishReason, contentBytes))
	}
	if contentBytes != 0 {
		return conversationProtocolViolation("provider_tool_mixed_content", fmt.Errorf("strict Tool response invalid: reason=mixed_content finish=%q calls=1 content_bytes=%d", result.FinishReason, contentBytes))
	}
	if !validStepCall(call, in.MaxArgumentBytes) {
		return conversationProtocolViolation("provider_tool_call_shape_invalid", fmt.Errorf("strict Tool response invalid: reason=call_shape finish=%q calls=1 content_bytes=0", result.FinishReason))
	}
	if err := contract.contract.Validate([]byte(call.Arguments), in.MaxArgumentBytes); err != nil {
		return conversationProtocolViolation("provider_tool_arguments_invalid", fmt.Errorf("strict Tool response invalid: reason=arguments_schema finish=%q calls=1 content_bytes=0", result.FinishReason))
	}
	return nil
}

func (m *ConversationModel) stepPayload(in agentsdk.ConversationStepRequest) (map[string]any, error) {
	payload, _, err := m.prepareStepPayload(in, false)
	return payload, err
}

func (m *ConversationModel) stepPayloadForSizing(in agentsdk.ConversationStepRequest) (map[string]any, error) {
	payload, _, err := m.prepareStepPayload(in, true)
	return payload, err
}

func (m *ConversationModel) prepareStepPayload(in agentsdk.ConversationStepRequest, sizing bool) (map[string]any, *conversationStrictToolContract, error) {
	projectedMessages, continuations, err := projectStepRequestMessages(in, !sizing)
	if err != nil {
		return nil, nil, err
	}
	in.Messages = projectedMessages
	strictTool, err := m.strictToolContract(in)
	if err != nil {
		return nil, nil, err
	}
	encodeContent := encodeModelContent
	if sizing {
		encodeContent = encodeModelContentForSizing
	}
	payload := map[string]any{"model": m.config.Model, "stream": true}
	m.applyReasoning(payload, in.ReasoningEffort)
	maxOutputTokens := m.stepMaxOutputTokens(in)
	tools := make([]any, 0, len(in.Tools))
	for _, tool := range in.Tools {
		fn := map[string]any{"name": tool.Key, "description": tool.Description, "parameters": tool.InputSchema}
		switch m.config.Protocol {
		case ConversationProtocolChat:
			if strictTool != nil {
				fn["strict"] = true
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		case ConversationProtocolMessages:
			tools = append(tools, map[string]any{"name": tool.Key, "description": tool.Description, "input_schema": tool.InputSchema})
		case ConversationProtocolResponses:
			fn["type"], fn["strict"] = "function", false
			tools = append(tools, fn)
		}
	}
	if len(tools) > 0 {
		if m.config.Protocol == ConversationProtocolMessages {
			tools[len(tools)-1].(map[string]any)["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		payload["tools"] = tools
	}
	if in.RequireToolCall {
		if strictTool != nil {
			payload["parallel_tool_calls"] = false
		}
		if m.config.ToolChoiceMode == ConversationToolChoiceAuto {
			payload["tool_choice"] = "auto"
		} else if len(in.Tools) == 1 {
			// A code-owned plan narrows the catalog to one next Tool. Bind the
			// provider to that exact function instead of relying on a prose
			// instruction or a generic "required" choice.
			switch m.config.Protocol {
			case ConversationProtocolChat:
				payload["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": in.Tools[0].Key}}
			case ConversationProtocolMessages:
				payload["tool_choice"] = map[string]any{"type": "tool", "name": in.Tools[0].Key}
			case ConversationProtocolResponses:
				payload["tool_choice"] = map[string]any{"type": "function", "name": in.Tools[0].Key}
			}
		} else {
			switch m.config.Protocol {
			case ConversationProtocolMessages:
				// Messages uses "any" as a tool-selection policy: the model must
				// choose one declared tool. It is not a JSON Schema type; every
				// selected tool argument still passes the server-side JSONContract.
				payload["tool_choice"] = map[string]any{"type": "any"}
			default:
				payload["tool_choice"] = "required"
			}
		}
	}
	items := make([]any, 0, len(in.Messages))
	system := []string{}
	systemBlocks := []any{}
	stableSystemEnd := -1
	prefixOpen := true
	stableSources := map[string]bool{}
	if in.Context != nil {
		for _, reference := range in.Context.Sources {
			stableSources[reference.Key] = reference.StablePrefix
		}
	}
	for index, message := range in.Messages {
		providerRole, roleErr := conversationProviderRole(message.Role, true)
		if roleErr != nil {
			return nil, nil, roleErr
		}
		switch m.config.Protocol {
		case ConversationProtocolChat:
			item := map[string]any{"role": providerRole, "content": encodeContent(m.config.Protocol, message.Content, message.ContentBlocks)}
			if message.ToolCallID != "" {
				item["tool_call_id"] = message.ToolCallID
			}
			if len(message.ToolCalls) > 0 {
				calls := make([]any, 0, len(message.ToolCalls))
				for _, call := range message.ToolCalls {
					calls = append(calls, map[string]any{"id": call.ID, "type": "function", "function": map[string]any{"name": call.Name, "arguments": call.Arguments}})
				}
				item["tool_calls"] = calls
			}
			if len(message.ProviderState) > 0 {
				var continuation map[string]json.RawMessage
				if json.Unmarshal(message.ProviderState, &continuation) != nil {
					return nil, nil, fmt.Errorf("invalid chat continuation")
				}
				for key, value := range continuation {
					if key != "reasoning_content" && key != "reasoning" {
						return nil, nil, fmt.Errorf("unsupported chat continuation field")
					}
					if continuations.Preserve(index) {
						item[key] = value
					}
				}
			}
			items = append(items, item)
		case ConversationProtocolMessages:
			if providerRole == "system" {
				if len(items) != 0 {
					return nil, nil, fmt.Errorf("Messages requires leading system instructions")
				}
				system = append(system, message.Content)
				systemBlocks = append(systemBlocks, map[string]any{"type": "text", "text": message.Content})
				stable, registered := stableSources[message.ContextSourceKey]
				if prefixOpen && (!registered || stable) {
					stableSystemEnd = len(systemBlocks) - 1
				} else {
					prefixOpen = false
				}
				continue
			}
			prefixOpen = false
			role := providerRole
			blocks := []any{}
			if message.Role == "tool" {
				role = "user"
				blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": message.ToolCallID, "content": message.Content, "is_error": message.IsError})
			} else if len(message.ProviderState) > 0 {
				if err := validateContinuation(message, ConversationProtocolMessages); err != nil {
					return nil, nil, err
				}
				if continuations.Preserve(index) {
					if err := json.Unmarshal(message.ProviderState, &blocks); err != nil {
						return nil, nil, fmt.Errorf("decode Messages continuation: %w", err)
					}
				} else {
					if message.Content != "" || len(message.ContentBlocks) > 0 {
						if encoded, ok := encodeContent(m.config.Protocol, message.Content, message.ContentBlocks).([]any); ok {
							blocks = append(blocks, encoded...)
						} else if message.Content != "" {
							blocks = append(blocks, map[string]any{"type": "text", "text": message.Content})
						}
					}
					for _, call := range message.ToolCalls {
						blocks = append(blocks, map[string]any{"type": "tool_use", "id": call.ID, "name": call.Name, "input": json.RawMessage(call.Arguments)})
					}
				}
			} else {
				if message.Content != "" || len(message.ContentBlocks) > 0 {
					if encoded, ok := encodeContent(m.config.Protocol, message.Content, message.ContentBlocks).([]any); ok {
						blocks = append(blocks, encoded...)
					} else if message.Content != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": message.Content})
					}
				}
				for _, call := range message.ToolCalls {
					blocks = append(blocks, map[string]any{"type": "tool_use", "id": call.ID, "name": call.Name, "input": json.RawMessage(call.Arguments)})
				}
			}
			// Adjacent tool results must be in one user message immediately
			// following the assistant's tool_use blocks.
			if len(items) > 0 && items[len(items)-1].(map[string]any)["role"] == role {
				last := items[len(items)-1].(map[string]any)
				last["content"] = append(last["content"].([]any), blocks...)
			} else {
				items = append(items, map[string]any{"role": role, "content": blocks})
			}
		case ConversationProtocolResponses:
			if message.Role == "tool" {
				items = append(items, map[string]any{"type": "function_call_output", "call_id": message.ToolCallID, "output": message.Content})
			} else if len(message.ProviderState) > 0 {
				if err := validateContinuation(message, ConversationProtocolResponses); err != nil {
					return nil, nil, err
				}
				if continuations.Preserve(index) {
					var output []any
					if err := json.Unmarshal(message.ProviderState, &output); err != nil {
						return nil, nil, fmt.Errorf("decode Responses continuation: %w", err)
					}
					items = append(items, output...)
				} else {
					if message.Content != "" || len(message.ContentBlocks) > 0 {
						items = append(items, map[string]any{"role": providerRole, "content": encodeContent(m.config.Protocol, message.Content, message.ContentBlocks)})
					}
					for _, call := range message.ToolCalls {
						items = append(items, map[string]any{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": call.Arguments})
					}
				}
			} else {
				if message.Content != "" || len(message.ContentBlocks) > 0 {
					items = append(items, map[string]any{"role": providerRole, "content": encodeContent(m.config.Protocol, message.Content, message.ContentBlocks)})
				}
				for _, call := range message.ToolCalls {
					items = append(items, map[string]any{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": call.Arguments})
				}
			}
		}
	}
	if m.config.Protocol == ConversationProtocolChat && strictTool != nil {
		items = strictTool.injectChatInstruction(items)
	}
	switch m.config.Protocol {
	case ConversationProtocolChat:
		payload["messages"], payload["stream_options"] = items, map[string]any{"include_usage": true}
		if err := m.applyChatMaxOutputTokens(payload, maxOutputTokens); err != nil {
			return nil, nil, err
		}
	case ConversationProtocolMessages:
		payload["messages"], payload["max_tokens"] = items, maxOutputTokens
		if len(system) > 0 {
			if stableSystemEnd >= 0 {
				systemBlocks[stableSystemEnd].(map[string]any)["cache_control"] = map[string]any{"type": "ephemeral"}
			}
			payload["system"] = systemBlocks
		}
	case ConversationProtocolResponses:
		payload["input"], payload["max_output_tokens"], payload["store"] = items, maxOutputTokens, false
		if !m.config.DisableProtocolContinuation {
			payload["include"] = []string{"reasoning.encrypted_content"}
		}
	}
	return payload, strictTool, nil
}

func (m *ConversationModel) stepMaxOutputTokens(in agentsdk.ConversationStepRequest) int {
	maxOutputTokens := m.config.MaxOutputTokens
	if in.MaxOutputTokens > 0 {
		maxOutputTokens = min(maxOutputTokens, in.MaxOutputTokens)
	}
	return maxOutputTokens
}

func validateStepRequest(in agentsdk.ConversationStepRequest) error {
	return validateStepRequestMode(in, true)
}

func validateStepRequestMode(in agentsdk.ConversationStepRequest, requireData bool) error {
	_, _, err := projectStepRequestMessages(in, requireData)
	return err
}

// conversationProviderContinuationProjection owns the wire-only lifetime of
// opaque Provider reasoning. The normalized assistant call and durable Tool
// result remain authoritative. Once any call in that assistant turn fails,
// replaying its private reasoning would continue a trajectory whose premise is
// no longer true, so the encoder rebuilds the native call from normalized data.
// The persisted message is never mutated.
type conversationProviderContinuationProjection struct {
	owners      map[string]int
	invalidated map[int]struct{}
}

func newConversationProviderContinuationProjection() conversationProviderContinuationProjection {
	return conversationProviderContinuationProjection{}
}

func (projection *conversationProviderContinuationProjection) Bind(index int, message agentsdk.ConversationStepMessage) {
	if projection == nil || len(message.ProviderState) == 0 {
		return
	}
	if projection.owners == nil {
		projection.owners = make(map[string]int, len(message.ToolCalls))
	}
	for _, call := range message.ToolCalls {
		projection.owners[call.ID] = index
	}
}

func (projection *conversationProviderContinuationProjection) Settle(message agentsdk.ConversationStepMessage) {
	if projection == nil {
		return
	}
	owner, exists := projection.owners[message.ToolCallID]
	delete(projection.owners, message.ToolCallID)
	if !exists || !message.IsError {
		return
	}
	if projection.invalidated == nil {
		projection.invalidated = make(map[int]struct{})
	}
	projection.invalidated[owner] = struct{}{}
}

func (projection conversationProviderContinuationProjection) Preserve(index int) bool {
	_, invalidated := projection.invalidated[index]
	return !invalidated
}

// projectStepRequestMessages validates the complete message collection and
// returns a copy whose internal Context envelopes have been reduced to their
// canonical Provider payload. Validation and projection happen in the same
// pass so the hot path does not decode every immutable envelope twice.
func projectStepRequestMessages(in agentsdk.ConversationStepRequest, requireData bool) ([]agentsdk.ConversationStepMessage, conversationProviderContinuationProjection, error) {
	continuations := newConversationProviderContinuationProjection()
	if len(in.Messages) == 0 || len(in.Messages) > 4096 || len(in.Tools) > 128 || in.RequireToolCall && len(in.Tools) == 0 || in.MaxOutputBytes < 1 || in.MaxOutputBytes > maxResponseBytes || in.MaxArgumentBytes < 1 || in.MaxArgumentBytes > maxResponseBytes || in.MaxToolCalls < 1 || in.MaxToolCalls > 64 || in.MaxParallelTools < 0 || in.MaxParallelTools > 16 || len(in.IdempotencyKey) > 512 {
		return nil, continuations, fmt.Errorf("invalid model step limits")
	}
	if in.ReasoningEffort != "" && !validReasoningEffort(in.ReasoningEffort) {
		return nil, continuations, fmt.Errorf("invalid reasoning effort")
	}
	if !emptyConversationCapabilities(in.ModelCapabilities) && !in.ModelCapabilities.ProtocolContinuation {
		for _, message := range in.Messages {
			if len(message.ProviderState) > 0 {
				return nil, continuations, fmt.Errorf("model does not support protocol continuation")
			}
		}
	}
	names := map[string]bool{}
	definitions := make(map[string]agentsdk.ConversationToolDefinition, len(in.Tools))
	for _, tool := range in.Tools {
		var schema map[string]any
		if !conversationFunctionName.MatchString(tool.Key) || names[tool.Key] || strings.TrimSpace(tool.Version) == "" || !validModelText(tool.Description) || json.Unmarshal(tool.InputSchema, &schema) != nil || schema["type"] != "object" {
			return nil, continuations, fmt.Errorf("invalid model step tool definition")
		}
		names[tool.Key] = true
		definitions[tool.Key] = tool
	}
	pending, seen := map[string]bool{}, map[string]bool{}
	callNames := make(map[string]string)
	projected := make([]agentsdk.ConversationStepMessage, len(in.Messages))
	for index, message := range in.Messages {
		validateContent := validateModelContent
		if !requireData {
			validateContent = validateModelContentForSizing
		}
		for _, call := range message.ToolCalls {
			callNames[call.ID] = call.Name
		}
		if message.Role == "tool" {
			if definition, exists := definitions[callNames[message.ToolCallID]]; exists {
				var projectionErr error
				message.Content, projectionErr = projectModelToolContent(message.Content, definition)
				if projectionErr != nil {
					return nil, continuations, projectionErr
				}
			}
		}
		projection, projectionErr := newConversationProviderContextProjection(message.Role, message.Content, true)
		if projectionErr != nil {
			return nil, continuations, fmt.Errorf("invalid model step content: %w", projectionErr)
		}
		if len(message.ContentBlocks) == 0 {
			message.Content = projection.content
		}
		if err := validateContent(projection.role, message.Content, message.ContentBlocks, in.ModelCapabilities.ImageInput); err != nil {
			return nil, continuations, fmt.Errorf("invalid model step content: %w", err)
		}
		if len(message.ProviderState) > 0 && (message.Role != "assistant" || !json.Valid(message.ProviderState)) {
			return nil, continuations, fmt.Errorf("invalid model step continuation")
		}
		if message.Role == "tool" {
			if !pending[message.ToolCallID] || len(message.ToolCalls) != 0 {
				return nil, continuations, fmt.Errorf("tool result without pending call")
			}
			delete(pending, message.ToolCallID)
			continuations.Settle(message)
			projected[index] = message
			continue
		}
		if len(pending) > 0 || (projection.role != "system" && projection.role != "user" && projection.role != "assistant") || message.ToolCallID != "" || message.IsError || (len(message.ToolCalls) > 0 && message.Role != "assistant") {
			return nil, continuations, fmt.Errorf("invalid model step message order")
		}
		for _, call := range message.ToolCalls {
			if !validStepCall(call, in.MaxArgumentBytes) || seen[call.ID] {
				return nil, continuations, fmt.Errorf("invalid or duplicate prior tool call")
			}
			pending[call.ID], seen[call.ID] = true, true
		}
		continuations.Bind(index, message)
		projected[index] = message
	}
	if len(pending) != 0 {
		return nil, continuations, fmt.Errorf("tool results missing")
	}
	return projected, continuations, nil
}

func validStepCall(call agentsdk.ConversationToolCall, maxBytes int) bool {
	var args map[string]json.RawMessage
	return call.ID != "" && len(call.ID) <= 256 && validModelText(call.ID) && conversationFunctionName.MatchString(call.Name) && len(call.Arguments) <= maxBytes && json.Unmarshal([]byte(call.Arguments), &args) == nil && args != nil
}

var _ agentsdk.ConversationAgentModel = (*ConversationModel)(nil)
