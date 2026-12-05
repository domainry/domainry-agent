package application

import (
	"context"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/definition"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-foundation/logging"
)

type TaskToolInvocation struct {
	Credential, TenantID, TaskRunID, Tool, IdempotencyKey string
	Input                                                 map[string]any
}

type TaskToolResult struct {
	knowledge     *agentmodel.AgentTaskKnowledgeEvidence
	Status        string                                `json:"status"`
	Tool          string                                `json:"tool"`
	CallRef       string                                `json:"call_ref"`
	Output        any                                   `json:"output,omitempty"`
	Proposal      any                                   `json:"proposal,omitempty"`
	Authorization agentmodel.AgentAuthorizationEvidence `json:"authorization"`
}

type TaskToolService struct {
	state     agentpersistence.AgentTaskStateService
	ledger    agentpersistence.AgentToolCallLedger
	host      modulehost.TaskHost
	proposals *ProposalService
}

// DeriveTaskToolIdempotencyKey binds a business operation to the durable task
// intent and normalized tool input, not to a provider attempt or a
// model-generated call ID. A retry may use a fresh model request identity but
// must still replay the same business effect as the same operation.
func DeriveTaskToolIdempotencyKey(request agentsdk.TaskRequest, tool string, input map[string]any) (string, error) {
	intent := strings.TrimSpace(request.IdempotencyKey)
	tool = strings.TrimSpace(tool)
	if strings.TrimSpace(request.TenantID) == "" || strings.TrimSpace(request.TaskRunID) == "" || intent == "" || tool == "" {
		return "", fmt.Errorf("Agent task tool operation identity is incomplete")
	}
	digest, err := stableHash(map[string]any{
		"tenant_id":   request.TenantID,
		"task_run_id": request.TaskRunID,
		"intent_key":  intent,
		"tool":        tool,
		"input":       input,
	})
	if err != nil {
		return "", fmt.Errorf("hash Agent Task Tool operation: %w", err)
	}
	return "agent-task-tool:" + digest, nil
}

func NewTaskToolService(state agentpersistence.AgentTaskStateService, ledger agentpersistence.AgentToolCallLedger, host modulehost.TaskHost, proposals ...*ProposalService) *TaskToolService {
	var proposalService *ProposalService
	if len(proposals) > 0 {
		proposalService = proposals[0]
	}
	return &TaskToolService{state: state, ledger: ledger, host: host, proposals: proposalService}
}

func (s *TaskToolService) Invoke(ctx context.Context, request TaskToolInvocation) (TaskToolResult, error) {
	return s.invoke(ctx, request, false)
}

// InvokeForTaskRunner creates and receipts a governed draft but leaves the
// waiting-approval transition to TaskExecutionService. That owner can then
// persist model, usage and authorization evidence under the same task lease.
func (s *TaskToolService) InvokeForTaskRunner(ctx context.Context, request TaskToolInvocation) (TaskToolResult, error) {
	return s.invoke(ctx, request, true)
}

func (s *TaskToolService) invoke(ctx context.Context, request TaskToolInvocation, deferApprovalTransition bool) (TaskToolResult, error) {
	if s == nil || s.state == nil || s.ledger == nil || s.host == nil {
		return TaskToolResult{}, unavailable("agent.tool.gateway_unavailable")
	}
	run, found, err := s.state.Get(ctx, request.TenantID, request.TaskRunID)
	if err != nil {
		return TaskToolResult{}, err
	}
	if !found || run.Status != agentmodel.AgentTaskRunRunning || run.CancelRequestedAt != nil || strings.TrimSpace(run.Lease.Owner) == "" || run.Lease.FencingToken <= 0 {
		return TaskToolResult{}, forbidden("agent.tool.task_scope_denied")
	}
	tool := strings.TrimSpace(request.Tool)
	current, err := authorizeTaskRun(ctx, s.host, run)
	if err != nil {
		return TaskToolResult{}, err
	}
	if !containsString(current.AllowedTools, tool) {
		return TaskToolResult{}, forbidden("agent.tool.tool_scope_denied")
	}
	authorization := current.Evidence
	inputHash, err := stableHash(request.Input)
	if err != nil {
		return TaskToolResult{}, fmt.Errorf("hash Agent Task Tool input: %w", err)
	}
	callRef, _, err := s.ledger.BeginAgentToolCall(ctx, agentpersistence.AgentToolCallStart{
		TenantID: run.TenantID, ProcessID: run.ProcessID, TaskRunID: run.ID,
		Tool: tool, InputHash: inputHash, Owner: run.Lease.Owner, FencingToken: run.Lease.FencingToken,
		MaxToolCalls: agentTaskMaxToolCalls(run.MaxToolCalls), CostUnits: definition.TaskToolCostUnits(tool), MaxCostUnits: agentTaskMaxCostUnits(run.MaxCostUnits),
		Authorization: authorization,
	})
	if err != nil {
		logging.RecordFailure(ctx, "agent_tool_begin_failed", err, logging.Failure{Stage: "tool_call_begin", Dependency: "tool_ledger"})
		return TaskToolResult{}, err
	}
	hostResult, err := s.host.InvokeTaskTool(ctx, modulehost.TaskToolRequest{
		Credential: request.Credential, TenantID: run.TenantID, ProcessID: run.ProcessID, TaskRunID: run.ID,
		Owner: run.Lease.Owner, FencingToken: run.Lease.FencingToken, Identity: current.Identity,
		TaskKey: run.TaskKey, TaskVersion: run.TaskVersion, Tool: tool, Input: cloneTaskMap(request.Input),
		IdempotencyKey: strings.TrimSpace(request.IdempotencyKey), PreviousEvidence: append(append([]agentmodel.AgentAuthorizationEvidence(nil), run.Evidence.Authorization...), current.Evidence),
	})
	result := TaskToolResult{Status: hostResult.Status, Tool: hostResult.Tool, CallRef: callRef, Output: hostResult.Output, Proposal: hostResult.Proposal, Authorization: hostResult.Authorization}
	if err == nil {
		result.knowledge, err = taskKnowledgeReceipt(request, hostResult)
		if err != nil {
			result.Status = "failed"
			result.Output = nil
			result.Proposal = nil
		}
	}
	if err != nil {
		finishErr := s.finishToolCall(ctx, run, result, callRef, err)
		if finishErr != nil {
			logging.RecordFailure(ctx, "agent_tool_finish_failed", finishErr, logging.Failure{Stage: "tool_call_finish", Dependency: "tool_ledger"})
			return TaskToolResult{}, finishErr
		}
		return result, err
	}
	if result.Status != "proposal_required" {
		if err := s.finishToolCall(ctx, run, result, callRef, nil); err != nil {
			logging.RecordFailure(ctx, "agent_tool_finish_failed", err, logging.Failure{Stage: "tool_call_finish", Dependency: "tool_ledger"})
			return TaskToolResult{}, err
		}
		return result, nil
	}
	if s.proposals == nil {
		if finishErr := s.finishToolCall(ctx, run, result, callRef, unavailable("agent.tool.proposal_unavailable")); finishErr != nil {
			logging.RecordFailure(ctx, "agent_tool_finish_failed", finishErr, logging.Failure{Stage: "tool_call_finish", Dependency: "tool_ledger"})
		}
		return TaskToolResult{}, unavailable("agent.tool.proposal_unavailable")
	}
	principal := current.Principal
	proposal, err := s.proposals.CreateHostDraft(ctx, result.Proposal, principal)
	if err != nil {
		if finishErr := s.finishToolCall(ctx, run, result, callRef, err); finishErr != nil {
			logging.RecordFailure(ctx, "agent_tool_finish_failed", finishErr, logging.Failure{Stage: "tool_call_finish", Dependency: "tool_ledger"})
		}
		return TaskToolResult{}, err
	}
	result.Proposal = proposal
	if err = s.finishToolCall(ctx, run, result, callRef, nil); err != nil {
		return TaskToolResult{}, err
	}
	if deferApprovalTransition {
		return result, nil
	}
	if _, err = s.state.WaitForApproval(ctx, run, run.Lease.Owner, run.Lease.FencingToken, proposal.ProposalID, run.Evidence); err != nil {
		return TaskToolResult{}, err
	}
	return result, nil
}

func (s *TaskToolService) finishToolCall(ctx context.Context, run agentmodel.AgentTaskRun, result TaskToolResult, callRef string, cause error) error {
	status, code := strings.TrimSpace(result.Status), ""
	if cause != nil {
		status, code = "failed", errorCode(cause, "agent.tool.failed")
	}
	// Once BeginAgentToolCall has durably reserved budget, its terminal receipt
	// must survive request cancellation and provider/tool deadlines. Otherwise a
	// timed-out read remains permanently "running" and hides the actual failure
	// from retry and workflow diagnostics.
	receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	outputHash, err := stableHash(map[string]any{"output": result.Output, "proposal": result.Proposal})
	if err != nil {
		return fmt.Errorf("hash Agent Task Tool receipt: %w", err)
	}
	return s.ledger.FinishAgentToolCall(receiptCtx, agentpersistence.AgentToolCallFinish{
		Knowledge: result.knowledge.Clone(),
		TenantID:  run.TenantID, TaskRunID: run.ID, CallRef: callRef, Status: status, ErrorCode: code,
		Owner: run.Lease.Owner, FencingToken: run.Lease.FencingToken,
		Evidence: map[string]any{"output_hash": outputHash}, Authorization: result.Authorization,
	})
}

func agentTaskMaxToolCalls(value int) int {
	if value > 0 {
		return value
	}
	return agentharness.DefaultMaxToolCalls
}

func agentTaskMaxCostUnits(value int) int {
	if value > 0 {
		return value
	}
	return execution.TaskCostBudgetUnits("")
}
