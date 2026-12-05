package task

import (
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

func TestResultPolicyOwnsProviderDisposition(t *testing.T) {
	policy := NewResultPolicy()
	authorization := modulehost.TaskAuthorization{Evidence: agentmodel.AgentAuthorizationEvidence{AllowedOutcomes: []string{"success", "manual_review"}}}
	decision, err := policy.Decide(authorization, agentsdk.TaskResult{Status: agentsdk.ProviderRunCompleted, Outcome: "manual_review"})
	if err != nil || decision.Status != agentmodel.AgentTaskRunManualReview || decision.Outcome != "manual_review" {
		t.Fatalf("decision=%+v err=%v", decision, err)
	}
	if _, err = policy.Decide(authorization, agentsdk.TaskResult{Status: agentsdk.ProviderRunCompleted, Outcome: "rejected"}); !errors.Is(err, ErrResultOutcomeUnauthorized) {
		t.Fatalf("unauthorized outcome error=%v", err)
	}
	failure := policy.ProviderFailure(agentsdk.TaskResult{Status: agentsdk.ProviderRunFailed, ErrorClass: string(agentsdk.ErrorClassUnavailable), ErrorCode: "provider.overloaded", Retryable: true})
	var sdkError *agentsdk.Error
	if !errors.As(failure, &sdkError) || sdkError.Code != "provider.overloaded" || !policy.ProviderRetryable(agentsdk.TaskResult{Retryable: true}) {
		t.Fatalf("failure=%v", failure)
	}
}
