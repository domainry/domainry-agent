package model

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func runModelAdapterErrorMappingConformance(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		code      string
		retryable bool
	}{
		{name: "access denied", status: http.StatusUnauthorized, code: "provider_access_denied"},
		{name: "quota exhausted", status: http.StatusPaymentRequired, code: "provider_quota_exhausted"},
		{name: "request invalid", status: http.StatusBadRequest, code: "provider_request_invalid"},
		{name: "request conflict", status: http.StatusConflict, code: "provider_request_invalid"},
		{name: "rate limited", status: http.StatusTooManyRequests, code: "provider_rate_limited", retryable: true},
		{name: "timeout", status: http.StatusRequestTimeout, code: "provider_timeout", retryable: true},
		{name: "unavailable", status: http.StatusBadGateway, code: "provider_unavailable", retryable: true},
	}
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		t.Run(protocol, func(t *testing.T) {
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						if test.status == http.StatusTooManyRequests {
							w.Header().Set("Retry-After", "1")
						}
						http.Error(w, "provider failure", test.status)
					}))
					defer server.Close()
					adapter, err := NewConversationModel(ConversationModelConfig{Protocol: protocol, URL: server.URL, Model: "selected", Client: server.Client()})
					if err != nil {
						t.Fatal(err)
					}
					_, err = adapter.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{
						Purpose: "summary", MaxOutputBytes: 1024,
						Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: providerPrincipalContext("map the provider failure")}},
					})
					var failure agentsdk.ConversationModelFailureProvider
					if !errors.As(err, &failure) {
						t.Fatalf("status %d was not classified: %v", test.status, err)
					}
					details := failure.ConversationModelFailureDetails()
					if details.ErrorCode != test.code || details.Retryable != test.retryable {
						t.Fatalf("status %d details=%+v", test.status, details)
					}
					var diagnostic interface{ ConversationModelSafeDiagnostic() string }
					if !errors.As(err, &diagnostic) || diagnostic.ConversationModelSafeDiagnostic() != fmt.Sprintf("http_status=%d", test.status) {
						t.Fatalf("status %d safe diagnostic was lost: %v", test.status, err)
					}
					if test.status == http.StatusTooManyRequests && details.RetryAfter != time.Second {
						t.Fatalf("status %d retry_after=%s", test.status, details.RetryAfter)
					}
				})
			}
		})
	}
}

func TestConversationProtocolErrorPreservesCauseAndClassification(t *testing.T) {
	cause := errors.New("model step finish does not match content")
	err := conversationProtocolError(cause)
	if !errors.Is(err, cause) {
		t.Fatalf("protocol cause was discarded: %v", err)
	}
	var failure agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &failure) {
		t.Fatalf("protocol failure was not classified: %v", err)
	}
	details := failure.ConversationModelFailureDetails()
	if details.ErrorCode != "provider_protocol_invalid" || !details.Retryable {
		t.Fatalf("protocol failure details=%+v", details)
	}
}
