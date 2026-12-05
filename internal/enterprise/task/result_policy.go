package task

import (
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

var (
	ErrResultPolicyInvalid       = errors.New("task result policy invalid")
	ErrResultOutcomeUnauthorized = errors.New("task result outcome unauthorized")
)

type ResultDecision struct {
	Status    agentmodel.AgentTaskRunStatus
	Outcome   string
	ErrorCode string
}

// ResultPolicy is the pure Enterprise owner of Provider-result disposition.
// It has no Store, Provider, clock, logger or schema engine; Application
// validates the returned business payload before committing this decision.
type ResultPolicy struct{}

func NewResultPolicy() *ResultPolicy { return &ResultPolicy{} }

func (policy *ResultPolicy) Decide(authorization modulehost.TaskAuthorization, result agentsdk.TaskResult) (ResultDecision, error) {
	if policy == nil {
		return ResultDecision{}, ErrResultPolicyInvalid
	}
	switch result.Status {
	case agentsdk.ProviderRunCompleted:
		outcome := strings.TrimSpace(result.Outcome)
		if outcome == "" || !resultPolicyContains(authorization.Evidence.AllowedOutcomes, outcome) {
			return ResultDecision{}, ErrResultOutcomeUnauthorized
		}
		return ResultDecision{Status: resultPolicyStatus(outcome), Outcome: outcome}, nil
	case agentsdk.ProviderRunCancelled:
		return ResultDecision{Status: agentmodel.AgentTaskRunCancelled, Outcome: "cancelled", ErrorCode: "agent.task.cancelled"}, nil
	case agentsdk.ProviderRunFailed:
		return ResultDecision{}, policy.ProviderFailure(result)
	default:
		return ResultDecision{}, fmt.Errorf("%w: Provider status %q", ErrResultPolicyInvalid, result.Status)
	}
}

func (policy *ResultPolicy) ProviderFailure(result agentsdk.TaskResult) error {
	class := agentsdk.ErrorClass(strings.TrimSpace(result.ErrorClass))
	if class == "" {
		class = agentsdk.ErrorClassInternal
	}
	code := strings.TrimSpace(result.ErrorCode)
	if code == "" {
		code = "agent.task.provider_failed"
	}
	return &agentsdk.Error{
		Class: class, Code: code, Message: "Agent task provider returned a terminal failure", Retryable: result.Retryable,
	}
}

func (policy *ResultPolicy) ProviderRetryable(result agentsdk.TaskResult) bool {
	return policy != nil && result.Retryable
}

func resultPolicyStatus(outcome string) agentmodel.AgentTaskRunStatus {
	switch strings.TrimSpace(outcome) {
	case "success":
		return agentmodel.AgentTaskRunSucceeded
	case "manual_review":
		return agentmodel.AgentTaskRunManualReview
	case "rejected":
		return agentmodel.AgentTaskRunRejected
	case "no_result":
		return agentmodel.AgentTaskRunNoResult
	default:
		return agentmodel.AgentTaskRunFailed
	}
}

func resultPolicyContains(values []string, target string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == target {
			return true
		}
	}
	return false
}
