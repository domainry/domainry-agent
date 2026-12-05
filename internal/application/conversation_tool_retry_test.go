package application

import (
	"context"
	"errors"
	"testing"

	toolsdk "github.com/domainry/domainry-tools-sdk"
)

func TestConversationToolFailureCodePreservesOnlyBoundedCodes(t *testing.T) {
	if code := conversationToolFailureCode(&toolsdk.Error{Class: "unavailable", Code: "runtime.conversation.business_unavailable"}); code != "runtime.conversation.business_unavailable" {
		t.Fatalf("code=%q", code)
	}
	if code := conversationToolFailureCode(&toolsdk.Error{Code: "unsafe code with spaces"}); code != "tool_failed" {
		t.Fatalf("unsafe code=%q", code)
	}
	if code := conversationToolFailureCode(context.DeadlineExceeded); code != "tool_timeout" {
		t.Fatalf("deadline code=%q", code)
	}
	if conversationToolRetryable(t.Context(), errors.New("deterministic")) {
		t.Fatal("deterministic failure was retryable")
	}
	if !conversationToolRetryable(t.Context(), &toolsdk.Error{Class: "unavailable", Code: "provider.unavailable", Retryable: true}) {
		t.Fatal("retryable Tool failure lost its durable scheduling classification")
	}
}
