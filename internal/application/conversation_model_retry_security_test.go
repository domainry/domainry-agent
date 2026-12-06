package application

import (
	"errors"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type hostileConversationModelFailure struct {
	details agentsdk.ConversationModelFailureDetails
}

func (failure hostileConversationModelFailure) Error() string {
	return "provider response contained secret-token and html"
}

func (failure hostileConversationModelFailure) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return failure.details
}

func TestConversationModelFailureDetailsRejectsProviderOwnedErrorCode(t *testing.T) {
	cause := hostileConversationModelFailure{details: agentsdk.ConversationModelFailureDetails{
		Retryable:  true,
		RetryAfter: 24 * time.Hour,
		ErrorCode:  strings.Repeat("<secret>", 100),
	}}
	details := conversationModelFailureDetails(cause)
	if details.ErrorCode != "provider_failed" || !details.Retryable || details.RetryAfter != time.Hour {
		t.Fatalf("provider failure metadata was not bounded: %#v", details)
	}
}

func TestConversationExecutionStreamFailureIsBoundedRetryableProviderFailure(t *testing.T) {
	cause := errors.New("invalid preview")
	for _, code := range []string{
		conversationStreamEventInvalid,
		conversationStreamEventOrderInvalid,
		conversationStreamToolIdentityInvalid,
		conversationStreamOutputInvalid,
	} {
		failure := conversationExecutionStreamFailure(code, cause)
		details := conversationModelFailureDetails(failure)
		if !errors.Is(failure, cause) || !details.Retryable || details.ErrorCode != code || conversationModelFailureCode(failure, "provider_failed") != code {
			t.Fatalf("code=%s details=%+v failure=%v", code, details, failure)
		}
	}
	failure := conversationExecutionStreamFailure("provider-owned-secret", cause)
	if details := conversationModelFailureDetails(failure); !errors.Is(failure, cause) || details.ErrorCode != conversationStreamEventInvalid || conversationModelFailureCode(failure, "provider_failed") != conversationStreamEventInvalid {
		t.Fatalf("unbounded stream category was preserved: details=%+v failure=%v", details, failure)
	}
}

func TestConversationModelFailureCodeRejectsProviderOwnedCategory(t *testing.T) {
	failure := hostileConversationModelFailure{details: agentsdk.ConversationModelFailureDetails{Retryable: true, ErrorCode: "provider-owned-secret-code"}}
	if code := conversationModelFailureCode(failure, "provider_failed"); code != "provider_failed" {
		t.Fatalf("provider-owned category reached Run state: %q", code)
	}
}

func TestConversationExecutionStreamReplayFailureHasBoundedCategory(t *testing.T) {
	cause := errors.New("provider response contained private arguments")
	failure := conversationExecutionStreamReplayFailure(cause)
	details := conversationModelFailureDetails(failure)
	if !errors.Is(failure, cause) || !details.Retryable || details.ErrorCode != "provider_stream_replay_conflict" {
		t.Fatalf("details=%+v failure=%v", details, failure)
	}
}
