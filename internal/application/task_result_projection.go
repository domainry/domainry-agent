package application

import (
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
)

// taskResultProjector is the Application boundary between the pure Enterprise
// result decision and the persistence completion DTO. Business output is
// accepted only after the frozen Task contract validates it.
type taskResultProjector struct {
	policy *enterprisetask.ResultPolicy
}

func newTaskResultProjector() *taskResultProjector {
	return &taskResultProjector{policy: enterprisetask.NewResultPolicy()}
}

func (projector *taskResultProjector) Project(
	authorization modulehost.TaskAuthorization,
	result agentsdk.TaskResult,
	externalRunID string,
	rawEvidenceRef string,
	evidence agentmodel.AgentTaskExecutionEvidence,
) (agentpersistence.AgentTaskRunCompletion, error) {
	if projector == nil || projector.policy == nil {
		return agentpersistence.AgentTaskRunCompletion{}, unavailable("agent.task.result_projector_unavailable")
	}
	decision, err := projector.policy.Decide(authorization, result)
	if err != nil {
		return agentpersistence.AgentTaskRunCompletion{}, fmt.Errorf("decide Task provider result: %w", err)
	}
	if result.Status == agentsdk.ProviderRunCompleted {
		if err := validateTaskOutput(authorization.Task.OutputSchema, result.Output, authorization.Task.ExecutionLimits.MaxOutputBytes); err != nil {
			return agentpersistence.AgentTaskRunCompletion{}, fmt.Errorf("validate Task output: %w", err)
		}
		evidence.TaskVersion = authorization.Task.Version
		evidence.AgentKey = authorization.Task.AgentKey
		evidence.Model = result.Model
		evidence.Usage = cloneTaskMap(result.Usage)
		evidence.Authorization = append(evidence.Authorization, authorization.Evidence)
	}
	completion := agentpersistence.AgentTaskRunCompletion{
		Status: decision.Status, Outcome: decision.Outcome, ErrorCode: decision.ErrorCode,
		Evidence: evidence,
	}
	if result.Status == agentsdk.ProviderRunCompleted {
		completion.Output = cloneTaskMap(result.Output)
		completion.ExternalRunID = strings.TrimSpace(externalRunID)
		completion.RawEvidenceRef = strings.TrimSpace(rawEvidenceRef)
	}
	return completion, nil
}

func (projector *taskResultProjector) ProviderFailure(result agentsdk.TaskResult) error {
	if projector == nil || projector.policy == nil {
		return unavailable("agent.task.result_projector_unavailable")
	}
	return projector.policy.ProviderFailure(result)
}

func (projector *taskResultProjector) ProviderRetryable(result agentsdk.TaskResult) bool {
	return projector != nil && projector.policy != nil && projector.policy.ProviderRetryable(result)
}
