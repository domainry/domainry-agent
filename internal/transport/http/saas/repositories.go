package saas

import (
	"context"
	"fmt"
	"net/http"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentstate "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type taskWorkflowCompletionRepository interface {
	ClaimTaskWorkflowCompletionDelivery(context.Context, agentstate.AgentTaskRun, int64, time.Time) (bool, error)
	ReleaseTaskWorkflowCompletionDelivery(context.Context, agentstate.AgentTaskRun, int64) (bool, error)
	UpdateTaskWorkflowCompletionDelivered(context.Context, agentstate.AgentTaskRun, int64) (bool, error)
}

func (s *Server) repositoryOperation(w http.ResponseWriter, r *http.Request, operation string) {
	if s.config.Repositories == nil {
		writeError(w, http.StatusServiceUnavailable, "agent.saas.repository_unavailable", "repository unavailable")
		return
	}
	state, tasks := s.config.Repositories.AgentStateRepository(), s.config.Repositories.AgentTaskRunRepository()
	definitions, _ := s.config.Repositories.(agentpersistence.DefinitionBinding)
	lifecycles := s.config.Lifecycle
	bad := func(err error) { writeError(w, http.StatusBadRequest, "agent.saas.request_invalid", err.Error()) }
	fail := func(err error) {
		writeRepositoryError(w, err)
	}
	switch operation {
	case "definitions.sync":
		var input agentpersistence.DefinitionSnapshot
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		if definitions == nil {
			writeError(w, 503, "agent.saas.repository_unavailable", "definition repository unavailable")
			return
		}
		if err := definitions.DefinitionRepository().SyncDefinitions(r.Context(), input); err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, struct{}{})
	case "definitions.snapshot":
		var input struct{}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		if definitions == nil {
			writeError(w, 503, "agent.saas.repository_unavailable", "definition repository unavailable")
			return
		}
		value, err := definitions.DefinitionRepository().DefinitionSnapshot(r.Context())
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "state.list":
		var input struct {
			TenantID string `json:"tenant_id"`
			Kind     string `json:"kind"`
			UserID   string `json:"user_id"`
			RoleKey  string `json:"role_key"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		value, err := state.List(r.Context(), input.TenantID, input.Kind, input.UserID, input.RoleKey)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "state.get":
		var input struct {
			TenantID string `json:"tenant_id"`
			Kind     string `json:"kind"`
			Key      string `json:"key"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		value, found, err := state.Get(r.Context(), input.TenantID, input.Kind, input.Key)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "state.put":
		var input struct {
			TenantID string                      `json:"tenant_id"`
			Value    agentstate.AgentStateRecord `json:"value"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		if err := state.Put(r.Context(), input.TenantID, input.Value); err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, struct{}{})
	case "state.put_batch":
		var input struct {
			TenantID string                        `json:"tenant_id"`
			Values   []agentstate.AgentStateRecord `json:"values"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		if err := state.PutBatch(r.Context(), input.TenantID, input.Values); err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, struct{}{})
	case "state.compare_and_swap":
		var input struct {
			TenantID string                      `json:"tenant_id"`
			Value    agentstate.AgentStateRecord `json:"value"`
			Expected int64                       `json:"expected_updated_at"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		swapped, err := state.CompareAndSwap(r.Context(), input.TenantID, input.Value, input.Expected)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]bool{"swapped": swapped})
	case "harness.commit":
		var input harness.CommitRequest
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(harnessports.CommitDecisionStore)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Harness commit store unavailable")
			return
		}
		value, err := repository.CommitDecision(r.Context(), input)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "harness.load_state":
		var input struct {
			RunNamespace string        `json:"run_namespace"`
			ScopeKey     string        `json:"scope_key"`
			RunID        harness.RunID `json:"run_id"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(harnessports.CommitDecisionStore)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Harness commit store unavailable")
			return
		}
		value, found, err := repository.LoadCommittedState(r.Context(), input.RunNamespace, input.ScopeKey, input.RunID)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "harness.load_effects":
		var input struct {
			RunNamespace string             `json:"run_namespace"`
			ScopeKey     string             `json:"scope_key"`
			RunID        harness.RunID      `json:"run_id"`
			EffectIDs    []harness.EffectID `json:"effect_ids"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(harnessports.PreparedEffectStore)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Harness prepared Effect store unavailable")
			return
		}
		value, err := repository.LoadPreparedEffects(r.Context(), input.RunNamespace, input.ScopeKey, input.RunID, input.EffectIDs)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "task.create_harness":
		var input struct {
			Value    agentstate.AgentTaskRun `json:"value"`
			Envelope harness.RunEnvelope     `json:"envelope"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(enterprisetask.AdmissionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Task Harness admission repository unavailable")
			return
		}
		value, replay, err := repository.CreateTaskRun(r.Context(), input.Value, input.Envelope)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "replay": replay})
	case "task.get":
		var input struct {
			TenantID string `json:"tenant_id"`
			RunID    string `json:"run_id"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		value, found, err := tasks.Get(r.Context(), input.TenantID, input.RunID)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "task.list":
		var input struct {
			TenantID string                              `json:"tenant_id"`
			Filter   agentpersistence.AgentTaskRunFilter `json:"filter"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		value, err := tasks.List(r.Context(), input.TenantID, input.Filter)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "task.claim_next":
		var input struct {
			TenantID string        `json:"tenant_id"`
			Owner    string        `json:"owner"`
			Now      time.Time     `json:"now"`
			Lease    time.Duration `json:"lease"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		value, found, err := tasks.ClaimNext(r.Context(), input.TenantID, input.Owner, input.Now, input.Lease)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "task.heartbeat":
		var input struct {
			TenantID string        `json:"tenant_id"`
			RunID    string        `json:"run_id"`
			Owner    string        `json:"owner"`
			Token    int64         `json:"token"`
			Now      time.Time     `json:"now"`
			Lease    time.Duration `json:"lease"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		value, err := tasks.Heartbeat(r.Context(), input.TenantID, input.RunID, input.Owner, input.Token, input.Now, input.Lease)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "task.save_running":
		s.saveTask(w, r, tasks, "running", bad, fail)
	case "task.save_waiting_approval":
		s.saveTask(w, r, tasks, "waiting", bad, fail)
	case "task.save_terminal_override":
		s.saveTask(w, r, tasks, "terminal", bad, fail)
	case "task.save_operational_transition":
		s.saveTask(w, r, tasks, "transition", bad, fail)
	case "task.request_cancel":
		var input struct {
			TenantID string    `json:"tenant_id"`
			RunID    string    `json:"run_id"`
			Reason   string    `json:"reason"`
			Now      time.Time `json:"now"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		value, changed, err := tasks.RequestCancel(r.Context(), input.TenantID, input.RunID, input.Reason, input.Now)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "changed": changed})
	case "task.worker_list":
		var input struct {
			Scope  agentpersistence.SystemScope        `json:"scope"`
			Filter agentpersistence.AgentTaskRunFilter `json:"filter"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(agentpersistence.AgentTaskRunSystemWorkerRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "worker repository unavailable")
			return
		}
		value, err := repository.ListAgentTaskRunsForWorker(r.Context(), input.Scope, input.Filter)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "task.worker_claim":
		var input struct {
			Scope agentpersistence.SystemScope `json:"scope"`
			Owner string                       `json:"owner"`
			Now   time.Time                    `json:"now"`
			Lease time.Duration                `json:"lease"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(agentpersistence.AgentTaskRunSystemWorkerRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "worker repository unavailable")
			return
		}
		value, found, err := repository.ClaimNextAgentTaskRunForWorker(r.Context(), input.Scope, input.Owner, input.Now, input.Lease)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "task.direct_claim":
		var input struct {
			TenantID string        `json:"tenant_id"`
			RunID    string        `json:"run_id"`
			Owner    string        `json:"owner"`
			Now      time.Time     `json:"now"`
			Lease    time.Duration `json:"lease"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(agentpersistence.AgentTaskRunDirectClaimRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "direct claim repository unavailable")
			return
		}
		value, found, err := repository.ClaimAgentTaskRun(r.Context(), input.TenantID, input.RunID, input.Owner, input.Now, input.Lease)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "task.workflow_completion_claim":
		var input struct {
			Value            agentstate.AgentTaskRun `json:"value"`
			ExpectedRevision int64                   `json:"expected_revision"`
			StaleBefore      time.Time               `json:"stale_before"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(taskWorkflowCompletionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Task workflow completion repository unavailable")
			return
		}
		updated, err := repository.ClaimTaskWorkflowCompletionDelivery(r.Context(), input.Value, input.ExpectedRevision, input.StaleBefore)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]bool{"updated": updated})
	case "task.workflow_completion_release", "task.workflow_completion_ack":
		var input struct {
			Value            agentstate.AgentTaskRun `json:"value"`
			ExpectedRevision int64                   `json:"expected_revision"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(taskWorkflowCompletionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Task workflow completion repository unavailable")
			return
		}
		var updated bool
		var err error
		if operation == "task.workflow_completion_release" {
			updated, err = repository.ReleaseTaskWorkflowCompletionDelivery(r.Context(), input.Value, input.ExpectedRevision)
		} else {
			updated, err = repository.UpdateTaskWorkflowCompletionDelivered(r.Context(), input.Value, input.ExpectedRevision)
		}
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]bool{"updated": updated})
	case "interactive.create_harness":
		var input struct {
			Value    agentstate.AgentInteractiveRun `json:"value"`
			Envelope harness.RunEnvelope            `json:"envelope"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(enterpriseinteractive.AdmissionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Interactive Harness admission repository unavailable")
			return
		}
		value, replay, err := repository.CreateInteractiveHarnessRun(r.Context(), input.Value, input.Envelope)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "replay": replay})
	case "interactive.get":
		var input struct {
			TenantID string `json:"tenant_id"`
			RunID    string `json:"run_id"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(agentpersistence.AgentInteractiveRunRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "interactive repository unavailable")
			return
		}
		value, found, err := repository.GetInteractiveRun(r.Context(), input.TenantID, input.RunID)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "interactive.list":
		var input struct {
			TenantID  string                                     `json:"tenant_id"`
			SessionID string                                     `json:"session_id"`
			UserID    string                                     `json:"user_id"`
			Filter    agentpersistence.AgentInteractiveRunFilter `json:"filter"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(agentpersistence.AgentInteractiveRunRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "interactive repository unavailable")
			return
		}
		value, err := repository.ListInteractiveRuns(r.Context(), input.TenantID, input.SessionID, input.UserID, input.Filter)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "interactive.claim":
		var input struct {
			TenantID string        `json:"tenant_id"`
			RunID    string        `json:"run_id"`
			Owner    string        `json:"owner"`
			Now      time.Time     `json:"now"`
			Lease    time.Duration `json:"lease"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(enterpriseinteractive.ExecutionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Interactive execution repository unavailable")
			return
		}
		value, found, err := repository.ClaimInteractiveRun(r.Context(), input.TenantID, input.RunID, input.Owner, input.Now, input.Lease)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "interactive.claim_next":
		var input struct {
			Owner string        `json:"owner"`
			Now   time.Time     `json:"now"`
			Lease time.Duration `json:"lease"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(enterpriseinteractive.ExecutionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Interactive execution repository unavailable")
			return
		}
		value, found, err := repository.ClaimNextInteractiveRun(r.Context(), input.Owner, input.Now, input.Lease)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"value": value, "found": found})
	case "interactive.heartbeat":
		var input struct {
			Claim enterpriseinteractive.RunLease `json:"claim"`
			Now   time.Time                      `json:"now"`
			Lease time.Duration                  `json:"lease"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(enterpriseinteractive.ExecutionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Interactive execution repository unavailable")
			return
		}
		renewed, err := repository.HeartbeatInteractiveRun(r.Context(), input.Claim, input.Now, input.Lease)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]bool{"renewed": renewed})
	case "interactive.save_claimed":
		var input struct {
			Value    agentstate.AgentInteractiveRun `json:"value"`
			Expected int64                          `json:"expected_revision"`
			Owner    string                         `json:"owner"`
			Fence    int64                          `json:"fence"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(enterpriseinteractive.ExecutionRepository)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "Interactive execution repository unavailable")
			return
		}
		saved, err := repository.SaveClaimedInteractiveRun(r.Context(), input.Value, input.Expected, input.Owner, input.Fence)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]bool{"saved": saved})
	case "tool.begin":
		var input agentpersistence.AgentToolCallStart
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(agentpersistence.AgentToolCallLedger)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "tool ledger unavailable")
			return
		}
		ref, attempt, err := repository.BeginAgentToolCall(r.Context(), input)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"ref": ref, "attempt": attempt})
	case "tool.finish":
		var input agentpersistence.AgentToolCallFinish
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		repository, ok := tasks.(agentpersistence.AgentToolCallLedger)
		if !ok {
			writeError(w, 503, "agent.saas.repository_unavailable", "tool ledger unavailable")
			return
		}
		if err := repository.FinishAgentToolCall(r.Context(), input); err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, struct{}{})
	case "lifecycle.list":
		var input struct {
			TenantID string                          `json:"tenant_id"`
			Query    agentpersistence.LifecycleQuery `json:"query"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		if lifecycles == nil {
			writeError(w, 503, "agent.saas.repository_unavailable", "lifecycle repository unavailable")
			return
		}
		value, err := lifecycles.ListLifecycleCandidates(r.Context(), input.TenantID, input.Query)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, value)
	case "lifecycle.delete_batch":
		var input struct {
			TenantID string                                `json:"tenant_id"`
			Values   []dataaccess.LifecycleDeleteCandidate `json:"values"`
		}
		if err := decode(r, &input); err != nil {
			bad(err)
			return
		}
		if len(input.Values) > dataaccess.LifecycleBatchLimit {
			bad(fmt.Errorf("Agent lifecycle delete batch has %d candidates; maximum is %d", len(input.Values), dataaccess.LifecycleBatchLimit))
			return
		}
		if lifecycles == nil {
			writeError(w, 503, "agent.saas.repository_unavailable", "lifecycle repository unavailable")
			return
		}
		value, err := lifecycles.DeleteLifecycleCandidates(r.Context(), input.TenantID, input.Values)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]int{"deleted": value})
	default:
		writeError(w, http.StatusNotFound, "agent.saas.operation_unknown", "unknown repository operation")
	}
}

func (s *Server) repositoryHandler(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.repositoryOperation(w, r, operation)
	}
}

func (*Server) saveTask(w http.ResponseWriter, r *http.Request, tasks agentpersistence.AgentTaskRunRepository, kind string, bad, fail func(error)) {
	var input struct {
		Value    agentstate.AgentTaskRun       `json:"value"`
		Owner    string                        `json:"owner"`
		Token    int64                         `json:"token"`
		Expected agentstate.AgentTaskRunStatus `json:"expected"`
	}
	if err := decode(r, &input); err != nil {
		bad(err)
		return
	}
	var err error
	switch kind {
	case "running":
		err = tasks.SaveRunning(r.Context(), input.Value, input.Owner, input.Token)
	case "waiting":
		err = tasks.SaveWaitingApproval(r.Context(), input.Value, input.Token)
	case "terminal":
		err = tasks.SaveTerminalOverride(r.Context(), input.Value, input.Token)
	default:
		err = tasks.SaveOperationalTransition(r.Context(), input.Value, input.Expected, input.Token)
	}
	if err != nil {
		fail(err)
		return
	}
	writeJSON(w, 200, struct{}{})
}
