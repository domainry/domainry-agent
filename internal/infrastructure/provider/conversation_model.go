package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
	ConversationProviderCompatible = "compatible"
	ConversationProviderGateway    = "gateway"
	ConversationProtocolChat       = "chat_completions"
	ConversationProtocolMessages   = "messages"
	ConversationProtocolResponses  = "responses"
	conversationIDHeader           = "x-conversation-id"
)

// URL is a complete endpoint override. BaseURL supplies a configured service
// origin for protocol routes; no external service domain is built into code.
type ConversationModelConfig struct {
	Provider, Protocol          string
	BaseURL                     string
	URL, APIKey, Model          string
	MaxOutputTokens             int
	ContextTokenLimit           int
	ImageInput                  bool
	StructuredOutput            bool
	DisableProtocolContinuation bool
	ReasoningEfforts            []string
	DefaultReasoningEffort      string
	Client                      *http.Client
}

func ConversationModelConfigFromEnvironment() ConversationModelConfig {
	return conversationModelConfigFromEnvironment("AGENT_CONVERSATION")
}

func ConversationPlanningModelConfigFromEnvironment() ConversationModelConfig {
	return conversationModelConfigFromEnvironment("AGENT_CONVERSATION_PLANNING")
}

func conversationModelConfigFromEnvironment(prefix string) ConversationModelConfig {
	contextLimit, _ := strconv.Atoi(strings.TrimSpace(os.Getenv(prefix + "_CONTEXT_TOKENS")))
	outputTokens := 0
	if raw := strings.TrimSpace(os.Getenv(prefix + "_MAX_OUTPUT_TOKENS")); raw != "" {
		var err error
		outputTokens, err = strconv.Atoi(raw)
		if err != nil || outputTokens <= 0 {
			outputTokens = -1
		}
	}
	efforts := []string{}
	for _, value := range strings.Split(os.Getenv(prefix+"_REASONING_EFFORTS"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			efforts = append(efforts, value)
		}
	}
	c := ConversationModelConfig{Provider: os.Getenv(prefix + "_PROVIDER"), Protocol: os.Getenv(prefix + "_PROTOCOL"), BaseURL: os.Getenv(prefix + "_BASE_URL"), URL: os.Getenv(prefix + "_MODEL_URL"), APIKey: os.Getenv(prefix + "_MODEL_API_KEY"), Model: os.Getenv(prefix + "_MODEL"), MaxOutputTokens: outputTokens, ContextTokenLimit: contextLimit, ImageInput: strings.EqualFold(strings.TrimSpace(os.Getenv(prefix+"_IMAGE_INPUT")), "true"), StructuredOutput: strings.EqualFold(strings.TrimSpace(os.Getenv(prefix+"_STRUCTURED_OUTPUT")), "true"), DisableProtocolContinuation: strings.EqualFold(strings.TrimSpace(os.Getenv(prefix+"_PROTOCOL_CONTINUATION")), "false"), ReasoningEfforts: efforts, DefaultReasoningEffort: os.Getenv(prefix + "_REASONING_EFFORT")}
	if strings.EqualFold(strings.TrimSpace(c.Provider), ConversationProviderGateway) && strings.TrimSpace(c.APIKey) == "" {
		c.APIKey = os.Getenv("AGENT_PROVIDER_API_KEY")
	}
	return c
}
func (c ConversationModelConfig) Configured() bool {
	return strings.TrimSpace(c.Provider+c.Protocol+c.BaseURL+c.URL+c.APIKey+c.Model) != ""
}

type ConversationModel struct{ config ConversationModelConfig }

func NewConversationModel(c ConversationModelConfig) (*ConversationModel, error) {
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	c.Protocol = strings.ToLower(strings.TrimSpace(c.Protocol))
	c.URL = strings.TrimSpace(c.URL)
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.Model = strings.TrimSpace(c.Model)
	c.APIKey = strings.TrimSpace(c.APIKey)
	c.DefaultReasoningEffort = strings.ToLower(strings.TrimSpace(c.DefaultReasoningEffort))
	if c.Provider == "" {
		c.Provider = ConversationProviderCompatible
	}
	if c.Protocol == "" {
		c.Protocol = ConversationProtocolChat
	}
	if c.Provider != ConversationProviderCompatible && c.Provider != ConversationProviderGateway {
		return nil, fmt.Errorf("unknown conversation provider")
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
		base, err := url.Parse(c.BaseURL)
		if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || (base.Path != "" && base.Path != "/") || (base.Scheme != "https" && base.Scheme != "http") {
			return nil, fmt.Errorf("conversation model base URL must be a service origin")
		}
		c.URL = c.BaseURL + route
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || c.Model == "" {
		return nil, fmt.Errorf("conversation model URL and model name are required")
	}
	if c.MaxOutputTokens == 0 {
		c.MaxOutputTokens = 4096
	}
	if c.MaxOutputTokens < 1 {
		return nil, fmt.Errorf("invalid conversation output token limit")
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
	sort.Strings(c.ReasoningEfforts)
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 120 * time.Second}
	}
	// API keys must not follow redirects to another origin (x-api-key is not a
	// sensitive header in net/http's built-in redirect policy).
	client := *c.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.Client = telemetry.InstrumentHTTPClientWithOptions(&client, "domainry.agent.conversation_model", telemetry.HTTPClientInstrumentationOptions{DisableDiagnosticContent: true})
	return &ConversationModel{config: c}, nil
}
func (m *ConversationModel) request(ctx context.Context, in agentsdk.ConversationModelRequest, stream bool) (*http.Response, error) {
	if in.MaxOutputBytes < 1 || len(in.Messages) == 0 || (in.Purpose != "reply" && in.Purpose != "summary" && in.Purpose != "memory") {
		return nil, fmt.Errorf("invalid conversation model request")
	}
	for _, message := range in.Messages {
		if (message.Role != "system" && message.Role != "user" && message.Role != "assistant") || validateModelContent(message.Role, message.Content, message.ContentBlocks, m.config.ImageInput) != nil {
			return nil, fmt.Errorf("invalid conversation message")
		}
	}
	if (in.ModelIdentity.Fingerprint != "" && in.ModelIdentity != m.ConversationModelIdentity()) || !m.compatibleCapabilities(in.ModelCapabilities) || !m.supportsReasoningEffort(in.ReasoningEffort) {
		return nil, &agentsdk.Error{Class: "conflict", Code: "agent.conversation.model_changed"}
	}
	payload := map[string]any{"model": m.config.Model, "stream": stream}
	m.applyReasoning(payload, in.ReasoningEffort)
	switch m.config.Protocol {
	case ConversationProtocolChat:
		messages := make([]any, 0, len(in.Messages))
		for _, message := range in.Messages {
			messages = append(messages, map[string]any{"role": message.Role, "content": encodeModelContent(m.config.Protocol, message.Content, message.ContentBlocks)})
		}
		payload["messages"] = messages
		tokenKey := "max_tokens"
		if m.config.Provider == ConversationProviderGateway {
			tokenKey = "max_completion_tokens"
		}
		payload[tokenKey] = m.config.MaxOutputTokens
		if stream {
			payload["stream_options"] = map[string]any{"include_usage": true}
		}
	case ConversationProtocolMessages:
		messages := []any{}
		system := []string{}
		for _, message := range in.Messages {
			if message.Role == "system" {
				if len(messages) > 0 {
					return nil, fmt.Errorf("Messages protocol requires leading system instructions")
				}
				system = append(system, message.Content)
			} else {
				messages = append(messages, map[string]any{"role": message.Role, "content": encodeModelContent(m.config.Protocol, message.Content, message.ContentBlocks)})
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
		messages := make([]any, 0, len(in.Messages))
		for _, message := range in.Messages {
			messages = append(messages, map[string]any{"role": message.Role, "content": encodeModelContent(m.config.Protocol, message.Content, message.ContentBlocks)})
		}
		payload["input"] = messages
		payload["max_output_tokens"] = m.config.MaxOutputTokens
		payload["store"] = false
	}
	return m.sendConversationPayload(ctx, payload, in.IdempotencyKey, in.ConversationID, stream)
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
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8193))
		resp.Body.Close()
		return nil, conversationHTTPError(resp.StatusCode, retryAfter, body)
	}
	return resp, nil
}
func validModelText(s string) bool         { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }
func presentJSON(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }
func (m *ConversationModel) GenerateConversation(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	resp, err := m.request(ctx, in, false)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return agentsdk.ConversationModelResult{}, conversationNetworkError(err)
	}
	if len(raw) > maxResponseBytes || !utf8.Valid(raw) {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("invalid conversation response size or encoding")
	}
	var out agentsdk.ConversationModelResult
	switch m.config.Protocol {
	case ConversationProtocolMessages:
		out, err = decodeMessages(raw)
	case ConversationProtocolResponses:
		out, err = decodeResponse(raw)
	default:
		out, err = decodeChat(raw)
	}
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	if !validModelText(out.Content) || strings.TrimSpace(out.Content) == "" || len(out.Content) > in.MaxOutputBytes {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("invalid conversation reply size or encoding (%d bytes, limit %d)", len(out.Content), in.MaxOutputBytes)
	}
	return out, nil
}

var _ agentsdk.ConversationModel = (*ConversationModel)(nil)
var _ agentsdk.ConversationStreamingModel = (*ConversationModel)(nil)
