package application

import (
	"context"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// taskProviderTerminalCompiler recognizes the ordinary terminal Provider path:
// one successful Provider Effect, no Tool capability, no Memory read/write and
// no approval/failure branch. Its Task projection commits in the same
// transaction as the Effect receipt and Kernel completion.
type taskProviderTerminalCompiler struct {
	state     taskProviderEffectSessionState
	session   *execution.RunSession
	run       agentmodel.AgentTaskRun
	lease     agentmodel.AgentTaskLease
	results   *taskResultProjector
	enabled   bool
	completed *agentmodel.AgentTaskRun
}

func (compiler *taskProviderTerminalCompiler) CompileTerminalEffects(
	_ context.Context,
	prepared []harness.PreparedEffect,
	outcomes []harnessports.EffectExecutionOutcome,
	settlements []harness.EffectSettlement,
) (execution.DecisionParticipants, bool, error) {
	if compiler == nil || !compiler.enabled || compiler.state == nil || compiler.session == nil || compiler.results == nil ||
		len(prepared) != 1 || len(outcomes) != 1 || len(settlements) != 1 || outcomes[0].Err != nil || !outcomes[0].Result.Valid() ||
		settlements[0].Outcome != harness.EffectOutcomeSucceeded {
		return execution.DecisionParticipants{}, false, nil
	}
	authorization, err := enterprisetask.DecodeProviderEffectAuthorization(prepared[0])
	if err != nil || len(authorization.AllowedTools) != 0 {
		return execution.DecisionParticipants{}, false, nil
	}
	outcome, err := enterprisetask.DecodeProviderEffectOutcome(outcomes[0].Result)
	if err != nil || outcome.Result.Status != agentsdk.ProviderRunCompleted || len(outcome.Result.MemoryCandidates) != 0 {
		return execution.DecisionParticipants{}, false, nil
	}
	completion, err := compiler.results.Project(
		authorization,
		outcome.Result,
		strings.TrimSpace(outcome.Result.ExternalRunID),
		outcome.RawEvidenceRef,
		compiler.run.Evidence,
	)
	if err != nil {
		// Invalid product output is a business failure, not a Runtime compilation
		// failure. Let the normal settled-Effect outcome path classify it.
		return execution.DecisionParticipants{}, false, nil
	}
	if compiler.run.ProcessID != "" {
		completion.Reconciliation = taskWorkflowReconciliation()
	}
	completed, participants, err := compiler.state.compileTaskTerminalProjection(
		compiler.run,
		compiler.lease.Owner,
		compiler.lease.FencingToken,
		completion,
		compiler.session.State().Sequence()+1,
	)
	if err != nil {
		return execution.DecisionParticipants{}, false, fmt.Errorf("compile Task terminal projection: %w", err)
	}
	compiler.completed = &completed
	return participants, true, nil
}

func (compiler *taskProviderTerminalCompiler) Completed() *agentmodel.AgentTaskRun {
	if compiler == nil || compiler.completed == nil || compiler.session == nil || compiler.session.State().Status() != harness.RunStateCompleted {
		return nil
	}
	completed := *compiler.completed
	return &completed
}

func (s *TaskStateService) compileTaskTerminalProjection(
	run agentmodel.AgentTaskRun,
	owner string,
	token int64,
	completion agentpersistence.AgentTaskRunCompletion,
	kernelRevision uint64,
) (agentmodel.AgentTaskRun, execution.DecisionParticipants, error) {
	completed, err := s.projectTaskCompletion(run, owner, token, completion)
	if err != nil {
		return agentmodel.AgentTaskRun{}, execution.DecisionParticipants{}, err
	}
	projection := enterprisetask.StateProjection{
		Run: completed, ExpectedStatus: agentmodel.AgentTaskRunRunning, LeaseOwner: strings.TrimSpace(owner), Fence: token,
	}
	if !projection.Valid() || kernelRevision == 0 {
		return agentmodel.AgentTaskRun{}, execution.DecisionParticipants{}, fmt.Errorf("Task terminal projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterprisetask.StateProjectionContract, 1, projection)
	if err != nil {
		return agentmodel.AgentTaskRun{}, execution.DecisionParticipants{}, fmt.Errorf("freeze Task terminal projection: %w", err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterprisetask.StateProjectionHandlerKey, IdempotencyKey: taskProjectionIdempotencyKey(completed, kernelRevision), Payload: payload,
	}}}
	return completed, participants, nil
}
