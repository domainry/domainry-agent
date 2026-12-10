package saas

import (
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/capability"
	actioncontract "github.com/domainry/domainry-foundation/action"
)

const (
	agentSaaSRepositoryActionPrefix = "agent.saas.repository."

	actionAgentSaaSDescriptorRead      = "agent.saas.descriptor.read"
	actionAgentSaaSReadinessRead       = "agent.saas.readiness.read"
	actionAgentSaaSTaskProviderStart   = "agent.saas.task_provider.start"
	actionAgentSaaSTaskProviderPoll    = "agent.saas.task_provider.poll"
	actionAgentSaaSTaskProviderCancel  = "agent.saas.task_provider.cancel"
	actionAgentSaaSInteractiveRun      = "agent.saas.interactive_provider.run"
	actionAgentSaaSSessionsQuery       = "agent.saas.dialog_state.sessions.query"
	actionAgentSaaSSessionsUpsert      = "agent.saas.dialog_state.sessions.upsert"
	actionAgentSaaSSessionsSetArchived = "agent.saas.dialog_state.sessions.set_archived"
	actionAgentSaaSProposalsQuery      = "agent.saas.dialog_state.proposals.query"
	actionAgentSaaSProposalsGet        = "agent.saas.dialog_state.proposals.get"
	actionAgentSaaSProposalsStore      = "agent.saas.dialog_state.proposals.store"
	actionAgentSaaSProposalsDecide     = "agent.saas.dialog_state.proposals.decide"
)

type saasHTTPActionSpec struct {
	key, pattern, capabilityKey, capabilityLabel, label string
	effect                                              actioncontract.EffectClass
	risk                                                actioncontract.RiskLevel
	idempotency                                         string
}

// SaaSAuthorizationActions is the single source-owned manifest for Agent's
// standalone service protocol. Every route is service-identity-only and owns no
// human Role Permission; product Actions remain in agentsdk.AgentAuthorizationActions.
func SaaSAuthorizationActions() ([]actioncontract.ActionDefinition, error) {
	read, write := actioncontract.EffectRead, actioncontract.EffectWrite
	low, medium, high := actioncontract.RiskLow, actioncontract.RiskMedium, actioncontract.RiskHigh
	specs := []saasHTTPActionSpec{
		{actionAgentSaaSDescriptorRead, "GET /agent/v1/descriptor", "agent.saas.discovery", "Agent SaaS discovery", "Read service descriptor", read, low, "not_applicable"},
		{actionAgentSaaSReadinessRead, "GET /readyz", "agent.saas.discovery", "Agent SaaS discovery", "Read service readiness", read, low, "not_applicable"},
		{actionAgentSaaSTaskProviderStart, "POST /agent/v1/task-runs", "agent.saas.task_provider", "Agent provider execution", "Start provider task run", write, medium, "caller_key_required"},
		{actionAgentSaaSTaskProviderPoll, "GET /agent/v1/task-runs/{id}", "agent.saas.task_provider", "Agent provider execution", "Poll provider task run", read, low, "not_applicable"},
		{actionAgentSaaSTaskProviderCancel, "POST /agent/v1/task-runs/{id}/cancel", "agent.saas.task_provider", "Agent provider execution", "Cancel provider task run", write, medium, "caller_key_required"},
		{actionAgentSaaSInteractiveRun, "POST /agent/v1/interactive-runs", "agent.saas.interactive_provider", "Agent interactive provider", "Run interactive provider", write, medium, "caller_key_required"},
		{actionAgentSaaSSessionsQuery, "POST /agent/v1/dialog-state/sessions/query", "agent.saas.dialog_state", "Agent SaaS dialog state", "Query sessions", read, low, "not_applicable"},
		{actionAgentSaaSSessionsUpsert, "POST /agent/v1/dialog-state/sessions/upsert", "agent.saas.dialog_state", "Agent SaaS dialog state", "Upsert session", write, medium, "request_contract"},
		{actionAgentSaaSSessionsSetArchived, "POST /agent/v1/dialog-state/sessions/{id}/archive", "agent.saas.dialog_state", "Agent SaaS dialog state", "Set session archive state", write, medium, "natural"},
		{actionAgentSaaSProposalsQuery, "POST /agent/v1/dialog-state/proposals/query", "agent.saas.dialog_state", "Agent SaaS dialog state", "Query proposals", read, low, "not_applicable"},
		{actionAgentSaaSProposalsGet, "POST /agent/v1/dialog-state/proposals/{id}/get", "agent.saas.dialog_state", "Agent SaaS dialog state", "Read proposal", read, low, "not_applicable"},
		{actionAgentSaaSProposalsStore, "POST /agent/v1/dialog-state/proposals/store", "agent.saas.dialog_state", "Agent SaaS dialog state", "Store proposal", write, medium, "request_contract"},
		{actionAgentSaaSProposalsDecide, "POST /agent/v1/dialog-state/proposals/decide", "agent.saas.dialog_state", "Agent SaaS dialog state", "Decide proposal", write, high, "request_contract"},
		{agentsdk.ActionAgentScheduledConversationTaskStart, "POST /agent/v1/conversations/scheduled_task_start", "agent.saas.conversations", "Agent persistent conversations", "Accept scheduled background task", write, medium, "request_contract"},
		{agentsdk.ActionAgentBusinessEventConversationTaskAccept, "POST /agent/v1/conversations/business_event_task_accept", "agent.saas.conversations", "Agent persistent conversations", "Accept verified business-event task", write, medium, "request_contract"},

		{agentSaaSRepositoryActionPrefix + "definitions.sync", "POST /agent/v1/definitions/sync", "agent.saas.repository.definitions", "Agent definition repository", "Synchronize definitions", write, high, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "definitions.snapshot", "POST /agent/v1/definitions/snapshot", "agent.saas.repository.definitions", "Agent definition repository", "Read definition snapshot", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "state.list", "POST /agent/v1/internal/dialog-state/records/query", "agent.saas.repository.dialog_state", "Agent dialog-state repository", "Query state records", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "state.get", "POST /agent/v1/internal/dialog-state/records/get", "agent.saas.repository.dialog_state", "Agent dialog-state repository", "Read state record", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "state.put", "POST /agent/v1/internal/dialog-state/records/put", "agent.saas.repository.dialog_state", "Agent dialog-state repository", "Store state record", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "state.put_batch", "POST /agent/v1/internal/dialog-state/records/put-batch", "agent.saas.repository.dialog_state", "Agent dialog-state repository", "Store state record batch", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "state.compare_and_swap", "POST /agent/v1/internal/dialog-state/records/compare-and-swap", "agent.saas.repository.dialog_state", "Agent dialog-state repository", "Compare and swap state record", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "harness.commit", "POST /agent/v1/internal/harness/runs/commit", "agent.saas.repository.harness", "Agent Harness commit store", "Commit one Harness decision atomically", write, high, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "harness.load_state", "POST /agent/v1/internal/harness/runs/state", "agent.saas.repository.harness", "Agent Harness commit store", "Load committed Harness state", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "harness.load_effects", "POST /agent/v1/internal/harness/runs/effects", "agent.saas.repository.harness", "Agent Harness commit store", "Load prepared Harness effects", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "task.create_harness", "POST /agent/v1/internal/execution-state/task-runs/create-harness", "agent.saas.repository.task_state", "Agent task-state repository", "Create Task Harness run", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.get", "POST /agent/v1/internal/execution-state/task-runs/get", "agent.saas.repository.task_state", "Agent task-state repository", "Read task run", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "task.list", "POST /agent/v1/internal/execution-state/task-runs/query", "agent.saas.repository.task_state", "Agent task-state repository", "Query task runs", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "task.claim_next", "POST /agent/v1/internal/execution-state/task-runs/claim-next", "agent.saas.repository.task_state", "Agent task-state repository", "Claim next task run", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.heartbeat", "POST /agent/v1/internal/execution-state/task-runs/heartbeat", "agent.saas.repository.task_state", "Agent task-state repository", "Heartbeat task lease", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.save_running", "POST /agent/v1/internal/execution-state/task-runs/save-running", "agent.saas.repository.task_state", "Agent task-state repository", "Save running task", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.save_waiting_approval", "POST /agent/v1/internal/execution-state/task-runs/save-waiting", "agent.saas.repository.task_state", "Agent task-state repository", "Save waiting-approval task", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.save_terminal_override", "POST /agent/v1/internal/execution-state/task-runs/override", "agent.saas.repository.task_state", "Agent task-state repository", "Save terminal task override", write, high, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.save_operational_transition", "POST /agent/v1/internal/execution-state/task-runs/operate", "agent.saas.repository.task_state", "Agent task-state repository", "Save task operational transition", write, high, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.request_cancel", "POST /agent/v1/internal/execution-state/task-runs/request-cancel", "agent.saas.repository.task_state", "Agent task-state repository", "Request task cancellation", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.worker_list", "POST /agent/v1/internal/execution-state/task-runs/worker/query", "agent.saas.repository.task_state", "Agent task-state repository", "Query worker tasks", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "task.worker_claim", "POST /agent/v1/internal/execution-state/task-runs/worker/claim", "agent.saas.repository.task_state", "Agent task-state repository", "Claim worker task", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.direct_claim", "POST /agent/v1/internal/execution-state/task-runs/claim", "agent.saas.repository.task_state", "Agent task-state repository", "Claim task directly", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.workflow_completion_claim", "POST /agent/v1/internal/execution-state/task-runs/workflow-completion/claim", "agent.saas.repository.task_state", "Agent task-state repository", "Claim workflow completion delivery", write, high, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.workflow_completion_release", "POST /agent/v1/internal/execution-state/task-runs/workflow-completion/release", "agent.saas.repository.task_state", "Agent task-state repository", "Release workflow completion delivery", write, high, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "task.workflow_completion_ack", "POST /agent/v1/internal/execution-state/task-runs/workflow-completion/ack", "agent.saas.repository.task_state", "Agent task-state repository", "Acknowledge workflow completion delivery", write, high, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "interactive.create_harness", "POST /agent/v1/internal/execution-state/interactive-runs/create-harness", "agent.saas.repository.interactive_state", "Agent interactive-state repository", "Create Interactive Harness run", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "interactive.get", "POST /agent/v1/internal/execution-state/interactive-runs/get", "agent.saas.repository.interactive_state", "Agent interactive-state repository", "Read interactive run", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "interactive.list", "POST /agent/v1/internal/execution-state/interactive-runs/query", "agent.saas.repository.interactive_state", "Agent interactive-state repository", "Query interactive runs", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "interactive.claim", "POST /agent/v1/internal/execution-state/interactive-runs/claim", "agent.saas.repository.interactive_state", "Agent interactive-state repository", "Claim interactive run", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "interactive.claim_next", "POST /agent/v1/internal/execution-state/interactive-runs/claim-next", "agent.saas.repository.interactive_state", "Agent interactive-state repository", "Claim next interactive run", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "interactive.heartbeat", "POST /agent/v1/internal/execution-state/interactive-runs/heartbeat", "agent.saas.repository.interactive_state", "Agent interactive-state repository", "Heartbeat interactive run", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "interactive.save_claimed", "POST /agent/v1/internal/execution-state/interactive-runs/save-claimed", "agent.saas.repository.interactive_state", "Agent interactive-state repository", "Save claimed interactive run", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "tool.begin", "POST /agent/v1/internal/execution-state/tool-invocations/begin", "agent.saas.repository.tool_ledger", "Agent tool-call ledger", "Begin tool invocation", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "tool.finish", "POST /agent/v1/internal/execution-state/tool-invocations/finish", "agent.saas.repository.tool_ledger", "Agent tool-call ledger", "Finish tool invocation", write, medium, "request_contract"},
		{agentSaaSRepositoryActionPrefix + "lifecycle.list", "POST /agent/v1/lifecycle/executions/query", "agent.saas.repository.lifecycle", "Agent lifecycle repository", "Query lifecycle executions", read, low, "not_applicable"},
		{agentSaaSRepositoryActionPrefix + "lifecycle.delete_batch", "POST /agent/v1/lifecycle/executions/delete-batch", "agent.saas.repository.lifecycle", "Agent lifecycle repository", "Delete lifecycle execution batch", write, high, "request_contract"},
	}

	conversationActions, err := capability.AuthorizationActions()
	if err != nil {
		return nil, err
	}
	conversationEffects := map[string]actioncontract.EffectClass{}
	for _, action := range conversationActions {
		conversationEffects[action.Key] = action.EffectClass
	}
	for _, d := range agentsdk.ConversationHTTPDefinitions() {
		if d.Operation == "stream" || !capability.ConversationOperationSupported(d.Operation) {
			continue
		}
		effect, risk := write, medium
		if conversationEffects[agentsdk.ConversationActionPrefix+d.Operation] == read {
			effect, risk = read, low
		}
		specs = append(specs, saasHTTPActionSpec{conversationSaaSActionPrefix + d.Operation, "POST /agent/v1/conversations/" + d.Operation, "agent.saas.conversations", "Agent persistent conversations", d.Operation, effect, risk, "request_contract"})
	}
	registry := actioncontract.NewRegistry()
	for _, spec := range specs {
		definition, err := buildSaaSAction(spec)
		if err != nil {
			return nil, err
		}
		if err := registry.Register(definition); err != nil {
			return nil, fmt.Errorf("register Agent SaaS Action %q: %w", definition.Key, err)
		}
	}
	if err := registry.Freeze(); err != nil {
		return nil, fmt.Errorf("freeze Agent SaaS Action manifest: %w", err)
	}
	return registry.Definitions(), nil
}

func buildSaaSAction(spec saasHTTPActionSpec) (actioncontract.ActionDefinition, error) {
	method, route, found := strings.Cut(strings.TrimSpace(spec.pattern), " ")
	separator := strings.LastIndex(spec.key, ".")
	if !found || separator <= 0 || separator == len(spec.key)-1 {
		return actioncontract.ActionDefinition{}, fmt.Errorf("Agent SaaS Action %q has an invalid identity or route", spec.key)
	}
	definition := actioncontract.ActionDefinition{
		Key: spec.key, Owner: agentsdk.AgentAuthorizationOwner, SourceKind: "service_protocol",
		CapabilityKey: spec.capabilityKey, CapabilityLabel: spec.capabilityLabel,
		OperationKey: spec.key[separator+1:], OperationLabel: spec.label, Label: spec.label,
		Exposures:     []actioncontract.Exposure{actioncontract.ExposureOps},
		Authorization: actioncontract.Authorization{Strategy: actioncontract.AuthorizationSigned, PolicyKey: "agent.saas_api_key", Audiences: []string{agentsdk.AgentRuntimeServiceAudience}},
		HTTP:          &actioncontract.HTTPBinding{Method: method, RouteTemplate: route},
		EffectClass:   spec.effect, RiskLevel: spec.risk, IdempotencyDecision: spec.idempotency,
		AuditClass: "agent_saas_protocol", LifecycleStatus: actioncontract.LifecycleActive,
	}
	normalized, err := actioncontract.NormalizeDefinition(definition)
	if err != nil {
		return actioncontract.ActionDefinition{}, fmt.Errorf("normalize Agent SaaS Action %q: %w", spec.key, err)
	}
	return normalized, nil
}
