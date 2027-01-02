package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type conversationModelFailure struct {
	err     error
	details agentsdk.ConversationModelFailureDetails
}

type conversationHTTPStatusError struct {
	status int
	cause  error
}

func (failure *conversationHTTPStatusError) Error() string {
	return fmt.Sprintf("conversation Provider returned HTTP status %d", failure.status)
}

func (failure *conversationHTTPStatusError) Unwrap() error { return failure.cause }

// ConversationModelSafeDiagnostic deliberately exposes only the numeric HTTP
// status. Provider response bodies, endpoints, headers and credentials stay at
// the adapter boundary and never enter durable state or asynchronous logs.
func (failure *conversationHTTPStatusError) ConversationModelSafeDiagnostic() string {
	return fmt.Sprintf("http_status=%d", failure.status)
}

func (f *conversationModelFailure) Error() string { return f.err.Error() }
func (f *conversationModelFailure) Unwrap() error { return f.err }
func (f *conversationModelFailure) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	details := f.details
	details.Usage = cloneConversationUsage(details.Usage)
	return details
}

func cloneConversationUsage(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func conversationFailureWithDetails(err error, details agentsdk.ConversationModelFailureDetails) error {
	return &conversationModelFailure{err: err, details: details}
}

func conversationModelRefusal(usage map[string]any) error {
	return conversationFailureWithDetails(
		&agentsdk.Error{Class: "unavailable", Code: "agent.conversation.model_refused"},
		agentsdk.ConversationModelFailureDetails{ErrorCode: "model_refused", Usage: cloneConversationUsage(usage)},
	)
}

func conversationOutputTruncated(usage map[string]any) error {
	return conversationFailureWithDetails(
		&agentsdk.Error{Class: "unavailable", Code: "agent.conversation.model_output_truncated"},
		agentsdk.ConversationModelFailureDetails{ErrorCode: "model_output_truncated", Usage: cloneConversationUsage(usage)},
	)
}

func conversationOutputLimitError(err error, usage map[string]any) error {
	if err == nil {
		return nil
	}
	return conversationFailureWithDetails(
		fmt.Errorf("conversation model output exceeded the frozen byte budget: %w", err),
		agentsdk.ConversationModelFailureDetails{ErrorCode: "model_output_truncated", Usage: cloneConversationUsage(usage)},
	)
}

// conversationOutputBudgetError converts a Provider's explicit usage breach
// into a terminal, content-free failure. Retrying the same frozen request would
// repeat the same violated contract and spend more tokens, so this error is
// deliberately non-retryable while preserving usage for accounting/evidence.
func conversationOutputBudgetError(usage map[string]any, maxOutputTokens int) error {
	if len(usage) == 0 {
		return nil
	}
	outputTokens, found, err := conversationUsageCount(usage, "output_tokens", "completion_tokens")
	if err != nil {
		coded := &agentsdk.Error{Class: "unavailable", Code: "agent.conversation.provider_usage_invalid"}
		return conversationFailureWithDetails(
			errors.Join(coded, fmt.Errorf("validate Provider output-token usage: %w", err)),
			agentsdk.ConversationModelFailureDetails{ErrorCode: "provider_usage_invalid", Usage: cloneConversationUsage(usage)},
		)
	}
	if !found || outputTokens <= int64(maxOutputTokens) {
		return nil
	}
	coded := &agentsdk.Error{Class: "unavailable", Code: "agent.conversation.provider_output_budget_exceeded"}
	return conversationFailureWithDetails(
		errors.Join(coded, fmt.Errorf("Provider reported %d output tokens above frozen limit %d", outputTokens, maxOutputTokens)),
		agentsdk.ConversationModelFailureDetails{ErrorCode: "provider_output_budget_exceeded", Usage: cloneConversationUsage(usage)},
	)
}

// Stable, content-free error codes cross the provider/application boundary.
// Raw response bodies, endpoint URLs and credentials are never persisted.
func conversationHTTPError(status int, retryAfter time.Duration, responseBody ...[]byte) error {
	code := "provider_failed"
	retryable := false
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		code = "provider_access_denied"
	case http.StatusPaymentRequired:
		code = "provider_quota_exhausted"
	case http.StatusTooManyRequests:
		code = "provider_rate_limited"
		retryable = true
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		code = "provider_timeout"
		retryable = true
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		code = "provider_request_invalid"
		if len(responseBody) > 0 && conversationImageInputRejected(responseBody[0]) {
			code = "model_image_input_unsupported"
		}
	default:
		if status >= 400 && status < 500 {
			code = "provider_request_invalid"
		} else if status >= 500 {
			code = "provider_unavailable"
			retryable = true
		}
	}
	coded := &agentsdk.Error{Class: "unavailable", Code: "agent.conversation." + code, Retryable: retryable}
	err := &conversationHTTPStatusError{status: status, cause: coded}
	return conversationFailureWithDetails(err, agentsdk.ConversationModelFailureDetails{Retryable: retryable, RetryAfter: retryAfter, ErrorCode: code})
}

// conversationImageInputRejected intentionally recognizes only a small set of
// provider messages. The response body is never returned or persisted.
func conversationImageInputRejected(raw []byte) bool {
	if len(raw) == 0 || len(raw) > 8192 {
		return false
	}
	var envelope struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return false
	}
	encoded, err := json.Marshal(envelope.Error)
	if err != nil {
		return false
	}
	message := strings.ToLower(string(encoded))
	mentionsImage := strings.Contains(message, "image_url") || strings.Contains(message, "input_image") || strings.Contains(message, "image input")
	unsupported := strings.Contains(message, "unknown parameter") || strings.Contains(message, "not supported") || strings.Contains(message, "unsupported")
	return mentionsImage && unsupported
}
func conversationNetworkError(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout() {
		coded := &agentsdk.Error{Class: "unavailable", Code: "agent.conversation.provider_timeout", Retryable: true}
		return conversationFailureWithDetails(coded, agentsdk.ConversationModelFailureDetails{Retryable: true, ErrorCode: "provider_timeout"})
	}
	if errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF) {
		coded := &agentsdk.Error{Class: "unavailable", Code: "agent.conversation.provider_network", Retryable: true}
		return conversationFailureWithDetails(coded, agentsdk.ConversationModelFailureDetails{Retryable: true, ErrorCode: "provider_network"})
	}
	return err
}

// A provider may return syntactically valid SSE transport but end one model
// step with malformed or inconsistent protocol events. Retrying is safe here:
// the model step has not completed and no business tool has been executed yet.
// Preserve callback/storage errors and already-classified provider failures;
// those have their own retry semantics.
func conversationProtocolError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	var classified agentsdk.ConversationModelFailureProvider
	if errors.As(err, &classified) {
		return err
	}
	return conversationProtocolViolation("provider_protocol_invalid", fmt.Errorf("decode conversation provider stream: %w", err))
}

// conversationProtocolViolation retains the concrete Go cause while exposing
// only a code-owned, content-free category across the model/evaluation
// boundary. Provider response text and arguments never become an error code.
func conversationProtocolViolation(code string, cause error) error {
	if cause == nil {
		return nil
	}
	switch code {
	case "provider_protocol_invalid",
		"provider_tool_finish_invalid",
		"provider_tool_call_count_invalid",
		"provider_tool_name_invalid",
		"provider_tool_mixed_content",
		"provider_tool_call_shape_invalid",
		"provider_tool_arguments_invalid",
		"provider_tool_required_ignored":
	default:
		code = "provider_protocol_invalid"
	}
	coded := &agentsdk.Error{Class: "unavailable", Code: "agent.conversation." + code, Retryable: true}
	cause = errors.Join(coded, cause)
	// Keep the original parser cause in the returned chain. The request, task,
	// or worker responsibility boundary owns the single error log; durable Run
	// projections deliberately persist only the stable bounded category.
	return conversationFailureWithDetails(cause, agentsdk.ConversationModelFailureDetails{Retryable: true, ErrorCode: code})
}

func parseConversationRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(value)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

func withConversationFailureUsage(err error, usage map[string]any) error {
	if err == nil || len(usage) == 0 {
		return err
	}
	var provider agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &provider) {
		return err
	}
	details := provider.ConversationModelFailureDetails()
	details.Usage = cloneConversationUsage(usage)
	return conversationFailureWithDetails(err, details)
}
