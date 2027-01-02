package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-foundation/telemetry"
)

const (
	ConversationProviderCompatible    = "compatible"
	ConversationProviderGateway       = "gateway"
	ConversationProtocolChat          = "chat_completions"
	ConversationProtocolMessages      = "messages"
	ConversationProtocolResponses     = "responses"
	ConversationToolChoiceExact       = "exact"
	ConversationToolChoiceAuto        = "auto"
	ConversationToolChoiceStrictExact = "strict_exact"
	ConversationChatMaxTokens         = "max_tokens"
	ConversationChatMaxCompletion     = "max_completion_tokens"
	conversationIDHeader              = "x-conversation-id"
)

// URL is a complete endpoint override. BaseURL supplies a configured service
// origin for protocol routes; no external service domain is built into code.
type ConversationModelConfig struct {
	Provider, Protocol          string
	BaseURL                     string
	URL, APIKey, Model          string
	MaxOutputTokens             int
	ChatMaxOutputTokensField    string
	ContextTokenLimit           int
	ImageInput                  bool
	StructuredOutput            bool
	DisableProtocolContinuation bool
	ReasoningEfforts            []string
	DefaultReasoningEffort      string
	NoToolReasoningEffort       string
	NoToolMaxOutputTokens       int
	ToolChoiceMode              string
	UsagePricing                *ConversationUsagePricing
	Client                      *http.Client
}

func ConversationModelConfigFromEnvironment() ConversationModelConfig {
	return conversationModelConfigFromEnvironment("AGENT_CONVERSATION")
}

func ConversationPlanningModelConfigFromEnvironment() ConversationModelConfig {
	return conversationModelConfigFromEnvironment("AGENT_CONVERSATION_PLANNING")
}

func conversationModelConfigFromEnvironment(prefix string) ConversationModelConfig {
	contextLimit := 0
	if raw := strings.TrimSpace(os.Getenv(prefix + "_CONTEXT_TOKENS")); raw != "" {
		var err error
		contextLimit, err = strconv.Atoi(raw)
		if err != nil {
			contextLimit = -1
		}
	}
	outputTokens := 0
	if raw := strings.TrimSpace(os.Getenv(prefix + "_MAX_OUTPUT_TOKENS")); raw != "" {
		var err error
		outputTokens, err = strconv.Atoi(raw)
		if err != nil || outputTokens <= 0 {
			outputTokens = -1
		}
	}
	noToolOutputTokens := 0
	if raw := strings.TrimSpace(os.Getenv(prefix + "_NO_TOOL_MAX_OUTPUT_TOKENS")); raw != "" {
		var err error
		noToolOutputTokens, err = strconv.Atoi(raw)
		if err != nil || noToolOutputTokens <= 0 {
			noToolOutputTokens = -1
		}
	}
	efforts := []string{}
	for _, value := range strings.Split(os.Getenv(prefix+"_REASONING_EFFORTS"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			efforts = append(efforts, value)
		}
	}
	c := ConversationModelConfig{Provider: os.Getenv(prefix + "_PROVIDER"), Protocol: os.Getenv(prefix + "_PROTOCOL"), BaseURL: os.Getenv(prefix + "_BASE_URL"), URL: os.Getenv(prefix + "_MODEL_URL"), APIKey: os.Getenv(prefix + "_MODEL_API_KEY"), Model: os.Getenv(prefix + "_MODEL"), MaxOutputTokens: outputTokens, ChatMaxOutputTokensField: os.Getenv(prefix + "_CHAT_MAX_OUTPUT_TOKENS_FIELD"), ContextTokenLimit: contextLimit, ImageInput: strings.EqualFold(strings.TrimSpace(os.Getenv(prefix+"_IMAGE_INPUT")), "true"), StructuredOutput: strings.EqualFold(strings.TrimSpace(os.Getenv(prefix+"_STRUCTURED_OUTPUT")), "true"), DisableProtocolContinuation: strings.EqualFold(strings.TrimSpace(os.Getenv(prefix+"_PROTOCOL_CONTINUATION")), "false"), ReasoningEfforts: efforts, DefaultReasoningEffort: os.Getenv(prefix + "_REASONING_EFFORT"), NoToolReasoningEffort: os.Getenv(prefix + "_NO_TOOL_REASONING_EFFORT"), NoToolMaxOutputTokens: noToolOutputTokens, ToolChoiceMode: os.Getenv(prefix + "_TOOL_CHOICE_MODE")}
	if strings.EqualFold(strings.TrimSpace(c.Provider), ConversationProviderGateway) && strings.TrimSpace(c.APIKey) == "" {
		c.APIKey = os.Getenv("AGENT_PROVIDER_API_KEY")
	}
	return c
}
func (c ConversationModelConfig) Configured() bool {
	return strings.TrimSpace(c.Provider+c.Protocol+c.BaseURL+c.URL+c.APIKey+c.Model) != ""
}

type ConversationModel struct{ config ConversationModelConfig }

// ConversationModelFactoryVersion is consumed by the Agent model control
// plane at startup. It versions adapter code/protocol semantics independently
// from ConversationModelIdentity, which versions one concrete configuration.
func (*ConversationModel) ConversationModelFactoryVersion() string {
	return "domainry-http-conversation-model.v9"
}

func (*ConversationModel) ConversationModelTokenEstimatorName() string {
	return "protocol-payload-byte-upper-bound.v1"
}

func NewConversationModel(c ConversationModelConfig) (*ConversationModel, error) {
	// Normalization sorts reasoning efforts. Copy caller-owned slice storage so
	// concurrent per-request adapter construction cannot race through a shared
	// configuration and the constructor does not mutate its input.
	c.ReasoningEfforts = append([]string(nil), c.ReasoningEfforts...)
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	c.Protocol = strings.ToLower(strings.TrimSpace(c.Protocol))
	c.URL = strings.TrimSpace(c.URL)
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.Model = strings.TrimSpace(c.Model)
	c.APIKey = strings.TrimSpace(c.APIKey)
	c.DefaultReasoningEffort = strings.ToLower(strings.TrimSpace(c.DefaultReasoningEffort))
	c.NoToolReasoningEffort = strings.ToLower(strings.TrimSpace(c.NoToolReasoningEffort))
	c.ToolChoiceMode = strings.ToLower(strings.TrimSpace(c.ToolChoiceMode))
	c.ChatMaxOutputTokensField = strings.ToLower(strings.TrimSpace(c.ChatMaxOutputTokensField))
	if c.UsagePricing != nil {
		pricing := *c.UsagePricing
		c.UsagePricing = &pricing
	}
	if c.Provider == "" {
		c.Provider = ConversationProviderCompatible
	}
	if c.Protocol == "" {
		c.Protocol = ConversationProtocolChat
	}
	if c.ToolChoiceMode == "" {
		c.ToolChoiceMode = ConversationToolChoiceExact
	}
	if c.ToolChoiceMode != ConversationToolChoiceExact && c.ToolChoiceMode != ConversationToolChoiceAuto && c.ToolChoiceMode != ConversationToolChoiceStrictExact {
		return nil, fmt.Errorf("unknown conversation Tool choice mode")
	}
	if c.ToolChoiceMode == ConversationToolChoiceStrictExact && (c.Protocol != ConversationProtocolChat || !c.StructuredOutput) {
		return nil, fmt.Errorf("strict exact Tool choice requires chat protocol structured output")
	}
	if c.Provider != ConversationProviderCompatible && c.Provider != ConversationProviderGateway {
		return nil, fmt.Errorf("unknown conversation provider")
	}
	if c.Protocol == ConversationProtocolChat {
		// A compatible endpoint has the legacy OpenAI-compatible max_tokens
		// contract by default. A multi-model Gateway is transparent and cannot
		// infer the upstream model's wire field, so its capability must be
		// configured explicitly instead of being guessed from the Gateway name.
		if c.ChatMaxOutputTokensField == "" && c.Provider == ConversationProviderCompatible {
			c.ChatMaxOutputTokensField = ConversationChatMaxTokens
		}
		if c.ChatMaxOutputTokensField != ConversationChatMaxTokens && c.ChatMaxOutputTokensField != ConversationChatMaxCompletion {
			return nil, fmt.Errorf("chat max output tokens field must be configured as max_tokens or max_completion_tokens")
		}
	} else if c.ChatMaxOutputTokensField != "" {
		return nil, fmt.Errorf("chat max output tokens field requires chat protocol")
	}
	routes := map[string]string{ConversationProtocolChat: "/v1/chat/completions", ConversationProtocolMessages: "/v1/messages", ConversationProtocolResponses: "/v1/responses"}
	route, ok := routes[c.Protocol]
	if !ok {
		return nil, fmt.Errorf("unknown conversation protocol")
	}
	if c.Provider == ConversationProviderGateway {
		if c.APIKey == "" {
			return nil, fmt.Errorf("Gateway API key is required")
		}
	}
	if c.URL == "" && c.BaseURL != "" {
		if !validExternalServiceOrigin(c.BaseURL) {
			return nil, fmt.Errorf("conversation model base URL must be a service origin")
		}
		c.URL = c.BaseURL + route
	}
	if !validExternalEndpoint(c.URL) || c.Model == "" {
		return nil, fmt.Errorf("conversation model URL and model name are required")
	}
	if c.MaxOutputTokens == 0 {
		c.MaxOutputTokens = 4096
	}
	if c.MaxOutputTokens < 1 {
		return nil, fmt.Errorf("invalid conversation output token limit")
	}
	// A configured no-Tool cap is a performance policy, not an alias for the
	// provider-wide ceiling. Reject an equal value so deployments cannot claim
	// a narrow step budget while sending the full output allowance on the wire.
	if c.NoToolMaxOutputTokens < 0 || (c.NoToolMaxOutputTokens > 0 && c.NoToolMaxOutputTokens >= c.MaxOutputTokens) {
		return nil, fmt.Errorf("invalid no-Tool conversation output token limit")
	}
	if c.ContextTokenLimit < 0 || c.ContextTokenLimit > 100_000_000 {
		return nil, fmt.Errorf("invalid conversation context token limit")
	}
	seenEfforts := map[string]bool{}
	for index, effort := range c.ReasoningEfforts {
		effort = strings.ToLower(strings.TrimSpace(effort))
		if !validReasoningEffort(effort) || seenEfforts[effort] {
			return nil, fmt.Errorf("invalid conversation reasoning efforts")
		}
		seenEfforts[effort] = true
		c.ReasoningEfforts[index] = effort
	}
	if c.DefaultReasoningEffort != "" && !seenEfforts[c.DefaultReasoningEffort] {
		return nil, fmt.Errorf("default reasoning effort is not declared")
	}
	if c.NoToolReasoningEffort != "" && !seenEfforts[c.NoToolReasoningEffort] {
		return nil, fmt.Errorf("no-Tool reasoning effort is not declared")
	}
	if c.UsagePricing != nil {
		if err := c.UsagePricing.Validate(); err != nil {
			return nil, fmt.Errorf("invalid conversation usage pricing: %w", err)
		}
	}
	sort.Strings(c.ReasoningEfforts)
	// API keys must not follow redirects to another origin (x-api-key is not a
	// sensitive header in net/http's built-in redirect policy).
	// The application owns the tighter per-call deadline through Context. Keep
	// only a five-minute transport safety ceiling here so high-reasoning calls
	// are not canceled earlier than their frozen Run budget.
	c.Client = telemetry.InstrumentHTTPClientWithOptions(externalHTTPClient(c.Client, 5*time.Minute), "domainry.agent.conversation_model", telemetry.HTTPClientInstrumentationOptions{DisableDiagnosticContent: true})
	return &ConversationModel{config: c}, nil
}
func (m *ConversationModel) request(ctx context.Context, in agentsdk.ConversationModelRequest, stream bool) (*http.Response, error) {
	payload, err := m.conversationPayloadMode(in, stream, false)
	if err != nil {
		return nil, err
	}
	return m.sendConversationPayload(ctx, payload, in.IdempotencyKey, in.ConversationID, stream)
}

func (m *ConversationModel) conversationPayloadForSizing(in agentsdk.ConversationModelRequest) (map[string]any, error) {
	// The provider Adapter streams ordinary replies and uses bounded JSON for
	// summary/memory calls. Preserve that exact framing in the pure estimate.
	return m.conversationPayloadMode(in, in.Purpose == "reply", true)
}

type conversationProviderMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

func (m *ConversationModel) conversationPayloadMode(in agentsdk.ConversationModelRequest, stream, sizing bool) (map[string]any, error) {
	if in.MaxOutputBytes < 1 || len(in.Messages) == 0 || (in.Purpose != "reply" && in.Purpose != "summary" && in.Purpose != "memory") {
		return nil, fmt.Errorf("invalid conversation model request")
	}
	validateContent := validateModelContent
	encodeContent := encodeModelContent
	if sizing {
		validateContent = validateModelContentForSizing
		encodeContent = encodeModelContentForSizing
	}
	projectedMessages := make([]agentsdk.ConversationModelMessage, len(in.Messages))
	for index, message := range in.Messages {
		projection, projectionErr := newConversationProviderContextProjection(message.Role, message.Content, false)
		if projectionErr != nil {
			return nil, fmt.Errorf("invalid conversation message: %w", projectionErr)
		}
		projectedContent := projection.content
		// Attachment blocks bind their text block to the complete frozen
		// principal content. Keep that uncommon multimodal representation intact;
		// ordinary text-only context takes the compact payload path.
		if len(message.ContentBlocks) != 0 {
			projectedContent = message.Content
		}
		if validateContent(projection.role, projectedContent, message.ContentBlocks, m.config.ImageInput) != nil {
			return nil, fmt.Errorf("invalid conversation message")
		}
		projectedMessages[index] = message
		projectedMessages[index].Role = projection.role
		projectedMessages[index].Content = projectedContent
	}
	if (in.ModelIdentity.Fingerprint != "" && in.ModelIdentity != m.ConversationModelIdentity()) || !m.compatibleCapabilities(in.ModelCapabilities) || !m.supportsReasoningEffort(in.ReasoningEffort) {
		return nil, &agentsdk.Error{Class: "conflict", Code: "agent.conversation.model_changed"}
	}
	payload := map[string]any{"model": m.config.Model, "stream": stream}
	m.applyReasoning(payload, in.ReasoningEffort)
	switch m.config.Protocol {
	case ConversationProtocolChat:
		messages := make([]conversationProviderMessage, 0, len(projectedMessages))
		for _, message := range projectedMessages {
			messages = append(messages, conversationProviderMessage{Role: message.Role, Content: encodeContent(m.config.Protocol, message.Content, message.ContentBlocks)})
		}
		payload["messages"] = messages
		if err := m.applyChatMaxOutputTokens(payload, m.config.MaxOutputTokens); err != nil {
			return nil, err
		}
		if stream {
			payload["stream_options"] = map[string]any{"include_usage": true}
		}
	case ConversationProtocolMessages:
		messages := make([]conversationProviderMessage, 0, len(projectedMessages))
		system := []string{}
		for _, message := range projectedMessages {
			if message.Role == "system" {
				if len(messages) > 0 {
					return nil, fmt.Errorf("Messages protocol requires leading system instructions")
				}
				system = append(system, message.Content)
			} else {
				content := encodeContent(m.config.Protocol, message.Content, message.ContentBlocks)
				if len(messages) > 0 && messages[len(messages)-1].Role == message.Role {
					last := &messages[len(messages)-1]
					previousBlocks, blockErr := conversationMessagesContentBlocks(last.Content)
					if blockErr != nil {
						return nil, blockErr
					}
					currentBlocks, blockErr := conversationMessagesContentBlocks(content)
					if blockErr != nil {
						return nil, blockErr
					}
					last.Content = append(previousBlocks, currentBlocks...)
				} else {
					messages = append(messages, conversationProviderMessage{Role: message.Role, Content: content})
				}
			}
		}
		if len(messages) == 0 {
			return nil, fmt.Errorf("Messages protocol requires conversation messages")
		}
		payload["messages"] = messages
		payload["max_tokens"] = m.config.MaxOutputTokens
		if len(system) > 0 {
			payload["system"] = strings.Join(system, "\n\n")
		}
	case ConversationProtocolResponses:
		messages := make([]conversationProviderMessage, 0, len(projectedMessages))
		for _, message := range projectedMessages {
			messages = append(messages, conversationProviderMessage{Role: message.Role, Content: encodeContent(m.config.Protocol, message.Content, message.ContentBlocks)})
		}
		payload["input"] = messages
		payload["max_output_tokens"] = m.config.MaxOutputTokens
		payload["store"] = false
	}
	return payload, nil
}

// Text and tool-capable requests share authentication, cancellation, redirect
// policy and transport error handling; their wire contracts remain separate.
func (m *ConversationModel) sendConversationPayload(ctx context.Context, payload map[string]any, idempotencyKey, conversationID string, stream bool) (*http.Response, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	ctx = telemetry.WithHTTPClientDependency(ctx, "agent.conversation_model.generate", telemetry.HTTPDependencyExternal)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.config.URL, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	if m.config.Provider == ConversationProviderGateway && strings.TrimSpace(conversationID) != "" {
		req.Header.Set(conversationIDHeader, strings.TrimSpace(conversationID))
	}
	if m.config.APIKey != "" {
		if m.config.Provider == ConversationProviderGateway || m.config.Protocol == ConversationProtocolMessages {
			req.Header.Set("x-api-key", m.config.APIKey)
		} else {
			req.Header.Set("Authorization", "Bearer "+m.config.APIKey)
		}
	}
	if m.config.Protocol == ConversationProtocolMessages {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	resp, err := m.config.Client.Do(req)
	if err != nil {
		return nil, conversationNetworkError(err)
	}
	if resp.StatusCode/100 != 2 {
		retryAfter := parseConversationRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8193))
		closeErr := resp.Body.Close()
		httpErr := conversationHTTPError(resp.StatusCode, retryAfter, body)
		if readErr != nil || closeErr != nil {
			return nil, errors.Join(httpErr,
				wrapOptionalError("read model error response", readErr),
				wrapOptionalError("close model error response", closeErr),
			)
		}
		return nil, httpErr
	}
	return resp, nil
}

func wrapOptionalError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}
func validModelText(s string) bool         { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }
func presentJSON(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

func (m *ConversationModel) GenerateConversation(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	reply, err := m.readConversation(ctx, in)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	return reply.validatedText(in.MaxOutputBytes)
}

func (m *ConversationModel) readConversation(ctx context.Context, in agentsdk.ConversationModelRequest) (_ conversationReply, returnErr error) {
	resp, err := m.request(ctx, in, false)
	if err != nil {
		return conversationReply{}, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, conversationNetworkError(fmt.Errorf("close model response: %w", closeErr)))
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return conversationReply{}, conversationNetworkError(err)
	}
	if len(raw) > maxResponseBytes || !utf8.Valid(raw) {
		return conversationReply{}, fmt.Errorf("invalid conversation response size or encoding")
	}
	var out conversationReply
	switch m.config.Protocol {
	case ConversationProtocolMessages:
		out, err = decodeMessages(raw)
	case ConversationProtocolResponses:
		out, err = decodeResponse(raw)
	default:
		out, err = decodeChat(raw)
	}
	if err != nil {
		return conversationReply{}, err
	}
	priceErr := m.priceUsage(out.Usage, true)
	if priceErr != nil {
		priceErr = fmt.Errorf("price conversation response usage: %w", priceErr)
	}
	budgetErr := conversationOutputBudgetError(out.Usage, m.config.MaxOutputTokens)
	if err = errors.Join(budgetErr, priceErr); err != nil {
		return conversationReply{}, err
	}
	return out, nil
}

func (r conversationReply) validatedText(maxBytes int) (agentsdk.ConversationModelResult, error) {
	if !validModelText(r.Content) || strings.TrimSpace(r.Content) == "" || len(r.Content) > maxBytes {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("invalid conversation reply size or encoding (%d bytes, limit %d)", len(r.Content), maxBytes)
	}
	return r.ConversationModelResult, nil
}

var _ agentsdk.ConversationModel = (*ConversationModel)(nil)
var _ agentsdk.ConversationStreamingModel = (*ConversationModel)(nil)
