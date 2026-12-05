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
	failure := conversationExecutionStreamFailure(cause)
	details := conversationModelFailureDetails(failure)
	if !errors.Is(failure, cause) || !details.Retryable || details.ErrorCode != "provider_stream_event_invalid" {
		t.Fatalf("details=%+v failure=%v", details, failure)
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
