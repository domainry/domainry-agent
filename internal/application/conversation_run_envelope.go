package application

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

type conversationRunPolicyV1 struct {
	Lifecycle             *agentsdk.ConversationLifecycleManifest `json:"lifecycle,omitempty"`
	MaxSteps              int                                     `json:"max_steps"`
	MaxToolCalls          int                                     `json:"max_tool_calls"`
	MaxArgumentBytes      int                                     `json:"max_argument_bytes"`
	MaxParallelTools      int                                     `json:"max_parallel_tools"`
	ContextBytes          int                                     `json:"context_bytes"`
	MaxInputBytes         int                                     `json:"max_input_bytes"`
	MaxOutputBytes        int                                     `json:"max_output_bytes"`
	SummaryBytes          int                                     `json:"summary_bytes"`
	RunTimeoutMillis      int64                                   `json:"run_timeout_ms"`
	ExternalTimeoutMillis int64                                   `json:"external_timeout_ms"`
	InteractionTTLMillis  int64                                   `json:"interaction_ttl_ms"`
	RunPlanningEnabled    bool                                    `json:"run_planning_enabled"`
}

type backgroundConversationRunPolicyV1 struct {
	Execution         conversationRunPolicyV1         `json:"execution"`
	TaskID            string                          `json:"task_id"`
	AgreementRevision int64                           `json:"agreement_revision"`
	CompletionMode    string                          `json:"completion_mode"`
	Budget            agentsdk.ConversationTaskBudget `json:"budget"`
}

type peerConversationRunPolicyV1 struct {
	Execution         conversationRunPolicyV1 `json:"execution"`
	DelegationID      string                  `json:"delegation_id"`
	AgreementRevision int64                   `json:"agreement_revision"`
	TaskID            string                  `json:"task_id,omitempty"`
}

type conversationModelRunSnapshotV1 struct {
	Control         enterpriseconversation.ModelControlDescriptor `json:"control"`
	ReasoningEffort string                                        `json:"reasoning_effort,omitempty"`
	PolicyVersion   string                                        `json:"policy_version"`
}

func (s *conversationExecutionUseCases) conversationModelRunSnapshot(descriptor agentsdk.ConversationModelDescriptor) (conversationModelRunSnapshotV1, error) {
	control, err := s.modelControlForDescriptor(descriptor)
	if err != nil {
		return conversationModelRunSnapshotV1{}, err
	}
	return conversationModelRunSnapshotV1{Control: control, ReasoningEffort: descriptor.DefaultReasoningEffort, PolicyVersion: s.conversationModelPolicyVersion(control)}, nil
}

func (s *conversationExecutionUseCases) frozenConversationModelRetryPolicy() (harness.RetryPolicy, error) {
	if s != nil && s.modelRetryPolicy.Valid() {
		return s.modelRetryPolicy, nil
	}
	if s == nil {
		return harness.RetryPolicy{}, fmt.Errorf("Conversation Model retry policy is unavailable")
	}
	return compileConversationModelRetryPolicy(s.options)
}

func conversationHarnessRunID(authority agentsdk.ConversationAuthority, conversationID, clientMessageID string) (harness.RunID, error) {
	raw, err := json.Marshal(struct {
		RuntimeID       string `json:"runtime_id"`
		TenantID        string `json:"tenant_id"`
		ActorID         string `json:"actor_id"`
		ConversationID  string `json:"conversation_id"`
		ClientMessageID string `json:"client_message_id"`
	}{RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, ActorID: authority.UserID, ConversationID: conversationID, ClientMessageID: clientMessageID})
	if err != nil {
		return "", fmt.Errorf("encode Conversation Run identity: %w", err)
	}
	digest := harness.NewDigest(raw)
	return harness.RunID("crun_" + string(digest[:32])), nil
}

func frozenConversationSnapshotRef(key, version string, value any) (harness.SnapshotRef, error) {
	key, version = strings.TrimSpace(key), strings.TrimSpace(version)
	raw, err := json.Marshal(value)
	if err != nil {
		return harness.SnapshotRef{}, fmt.Errorf("encode snapshot %s: %w", key, err)
	}
	reference := harness.SnapshotRef{Key: key, Version: version, Digest: harness.NewDigest(raw)}
	if !reference.Valid() {
		return harness.SnapshotRef{}, fmt.Errorf("snapshot reference %q is invalid", key)
	}
	return reference, nil
}

func (s *conversationExecutionUseCases) InteractiveModelSnapshot(ctx context.Context) (harness.SnapshotRef, error) {
	descriptor, err := s.currentConversationModelDescriptor(ctx)
	if err != nil {
		return harness.SnapshotRef{}, err
	}
	version := strings.TrimSpace(descriptor.Identity.Fingerprint)
	if version == "" {
		version = "unversioned"
	}
	snapshot, err := s.conversationModelRunSnapshot(descriptor)
	if err != nil {
		return harness.SnapshotRef{}, err
	}
	return frozenConversationSnapshotRef(descriptor.Key, version, snapshot)
}

func (s *conversationExecutionUseCases) compileConversationRunEnvelope(ctx context.Context, conversation agentsdk.Conversation, in agentsdk.ConversationSend, authority agentsdk.ConversationAuthority) (harness.RunEnvelope, error) {
	if s == nil || s.runCompiler == nil {
		return harness.RunEnvelope{}, conversationFailure("unavailable", "run_compiler_unavailable")
	}
	conversationID := conversation.ID
	runID, err := conversationHarnessRunID(authority, conversationID, in.ClientMessageID)
	if err != nil {
		return harness.RunEnvelope{}, err
	}

	agentKey, agentVersion, agentValue := "default", "1", any(struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}{Key: "default", Version: "1"})
	if in.ExecutionAgent != nil {
		agentKey = in.ExecutionAgent.ID
		agentVersion = strconv.FormatInt(in.ExecutionAgent.Revision, 10)
		agentValue = in.ExecutionAgent
	} else if s.profile != nil {
		agentKey, agentVersion, agentValue = s.profile.Key, s.profile.Version, s.profile
	}
	agent, err := frozenConversationSnapshotRef(agentKey, agentVersion, agentValue)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("freeze Conversation Agent: %w", err)
	}

	descriptor, err := s.currentConversationModelDescriptor(ctx)
	if err != nil {
		return harness.RunEnvelope{}, err
	}
	modelVersion := strings.TrimSpace(descriptor.Identity.Fingerprint)
	if modelVersion == "" {
		modelVersion = "unversioned"
	}
	modelSnapshot, err := s.conversationModelRunSnapshot(descriptor)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Conversation Model control snapshot: %w", err)
	}
	model, err := frozenConversationSnapshotRef(descriptor.Key, modelVersion, modelSnapshot)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("freeze Conversation Model: %w", err)
	}

	definitions := []agentsdk.ConversationToolDefinition{}
	if s.options.ToolHost != nil {
		definitions, _, err = s.registeredExecutionCatalog(ctx, authority)
		if err != nil {
			return harness.RunEnvelope{}, err
		}
	}
	tools, err := frozenConversationSnapshotRef("conversation-tools", "1", definitions)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("freeze Conversation Tool catalog: %w", err)
	}

	policy := s.conversationRunPolicy(in.ExecutionLifecycle)
	policyRaw, err := json.Marshal(policy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("encode Conversation Run policy: %w", err)
	}
	retryPolicy, err := s.frozenConversationModelRetryPolicy()
	if err != nil {
		return harness.RunEnvelope{}, err
	}
	budgetPolicy, err := conversationHarnessBudgetPolicy(policy, retryPolicy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Conversation Harness budget: %w", err)
	}
	specMemoryPolicy, runMemoryPolicy, err := s.conversationHarnessMemoryPolicies(conversation.MemoryEnabled, conversation.MemoryPreference)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Conversation Memory policy: %w", err)
	}
	handlerDigest, err := s.harnessHandlerDigest()
	if err != nil {
		return harness.RunEnvelope{}, err
	}
	return s.runCompiler.Compile(enterpriseconversation.RunCompileRequest{
		RunID: runID, Mode: harness.RunModeInteractive, ConversationID: conversationID, Send: in, Authority: authority,
		Agent: agent, Model: model, ToolCatalog: tools, HandlerDigest: handlerDigest, ReleaseDigest: s.harnessReleaseDigest(), PolicyRevision: string(harness.NewDigest(policyRaw)), Policy: policy, RetryPolicy: retryPolicy, BudgetPolicy: budgetPolicy,
		SpecMemoryPolicy: specMemoryPolicy, RunMemoryPolicy: runMemoryPolicy,
	})
}

func (s *conversationExecutionUseCases) conversationHarnessMemoryPolicies(enabled bool, preference agentsdk.AgentMemoryPreference) (harness.MemoryPolicy, harness.MemoryPolicy, error) {
	providers := []string{agentsdk.AgentMemoryProviderPersonal, agentsdk.AgentMemoryProviderHistory}
	if len(conversationExternalMemoryProviders(s.options)) != 0 {
		providers = []string{"*"}
	}
	upper, err := harness.NewMemoryPolicy(harness.MemoryPolicy{
		Enabled: true, Read: true, Write: true, ProviderKeys: providers,
		RetrievalMode: harness.MemoryRetrievalHybrid, MaxItems: conversationMemoryContextItems, MaxBytes: conversationMemoryContextBytes,
	})
	if err != nil {
		return harness.MemoryPolicy{}, harness.MemoryPolicy{}, err
	}
	if !enabled || preference.Mode == agentsdk.AgentMemoryPreferenceDisabled {
		return upper, harness.DisabledMemoryPolicy(), nil
	}
	read, write := effectiveMemoryPreference(agentsdk.AgentMemoryPolicy{
		Enabled: true, ReferenceSaved: true, ReferenceHistory: true, RetrievalMode: agentsdk.AgentMemoryRetrievalHybrid, CandidateMode: agentsdk.AgentMemoryCandidateReview,
	}, preference)
	retrieval := ""
	if read {
		retrieval = harness.MemoryRetrievalHybrid
		if preference.RetrievalMode == agentsdk.AgentMemoryRetrievalLexical {
			retrieval = harness.MemoryRetrievalLexical
		}
	}
	run, err := harness.NewMemoryPolicy(harness.MemoryPolicy{
		Enabled: read || write, Read: read, Write: write, ProviderKeys: providers, RetrievalMode: retrieval,
		RequiredPartition: valueWhen(preference.ProjectOnly, agentsdk.ConversationMemoryScopeProject), MaxItems: conversationMemoryContextItems, MaxBytes: conversationMemoryContextBytes,
	})
	if err != nil || !run.Narrows(upper) {
		return harness.MemoryPolicy{}, harness.MemoryPolicy{}, harness.ErrMemoryPolicyInvalid
	}
	return upper, run, nil
}

func (s *conversationExecutionUseCases) conversationRunPolicy(lifecycle *agentsdk.ConversationLifecycleManifest) conversationRunPolicyV1 {
	return conversationRunPolicyV1{
		Lifecycle: lifecycle, MaxSteps: s.options.MaxSteps, MaxToolCalls: s.options.MaxToolCalls, MaxArgumentBytes: s.options.MaxArgumentBytes,
		MaxParallelTools: s.options.MaxParallelTools, ContextBytes: s.options.ContextBytes, MaxInputBytes: s.options.MaxInputBytes, MaxOutputBytes: s.options.MaxOutputBytes,
		SummaryBytes: s.options.SummaryBytes, RunTimeoutMillis: s.options.RunTimeout.Milliseconds(),
		ExternalTimeoutMillis: s.options.ExternalCallTimeout.Milliseconds(), InteractionTTLMillis: s.options.InteractionTTL.Milliseconds(), RunPlanningEnabled: s.options.RunPlanningEnabled || s.options.RunPlanner != nil,
	}
}

func conversationHarnessBudgetPolicy(policy conversationRunPolicyV1, retry harness.RetryPolicy) (harness.BudgetPolicy, error) {
	if policy.MaxSteps < 1 || policy.MaxToolCalls < 1 || policy.RunTimeoutMillis < 1 || !retry.Valid() {
		return harness.BudgetPolicy{}, fmt.Errorf("Conversation Harness budget inputs are invalid")
	}
	maxModelAttempts := int64(policy.MaxSteps) * int64(retry.MaxAttempts())
	if maxModelAttempts/int64(policy.MaxSteps) != int64(retry.MaxAttempts()) {
		return harness.BudgetPolicy{}, fmt.Errorf("Conversation Harness model-attempt budget overflows")
	}
	spec := harness.UnlimitedBudgetPolicy().Spec()
	spec.MaxSteps = int64(policy.MaxSteps)
	spec.MaxModelAttempts = maxModelAttempts
	spec.MaxToolCalls = int64(policy.MaxToolCalls)
	spec.MaxDurationMilliseconds = policy.RunTimeoutMillis
	return harness.NewBudgetPolicy(spec)
}

func (s *conversationExecutionUseCases) backgroundConversationAgentSnapshot(task agentsdk.ConversationTask) (harness.SnapshotRef, error) {
	if task.Agent != nil {
		return frozenConversationSnapshotRef(task.Agent.ID, strconv.FormatInt(task.Agent.Revision, 10), task.Agent)
	}
	if s.profile != nil {
		return frozenConversationSnapshotRef(s.profile.Key, s.profile.Version, s.profile)
	}
	return frozenConversationSnapshotRef("default", "1", struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}{Key: "default", Version: "1"})
}

func (s *conversationExecutionUseCases) backgroundConversationModelSnapshot(ctx context.Context, task agentsdk.ConversationTask) (harness.SnapshotRef, error) {
	if task.Model != nil {
		version := strings.TrimSpace(task.Model.Identity.Fingerprint)
		if version == "" {
			return harness.SnapshotRef{}, conversationFailure("conflict", "task_model_snapshot_invalid")
		}
		descriptor := agentsdk.ConversationModelDescriptor{Key: task.Model.Key, Identity: task.Model.Identity, Capabilities: task.Model.Capabilities, DefaultReasoningEffort: task.Model.ReasoningEffort}
		snapshot, err := s.conversationModelRunSnapshot(descriptor)
		if err != nil {
			return harness.SnapshotRef{}, err
		}
		return frozenConversationSnapshotRef(task.Model.Key, version, snapshot)
	}
	if task.Agent != nil && strings.TrimSpace(task.Agent.ModelKey) != "" && strings.TrimSpace(task.Agent.ModelIdentity.Fingerprint) != "" {
		descriptor := agentsdk.ConversationModelDescriptor{Key: task.Agent.ModelKey, Identity: task.Agent.ModelIdentity, Capabilities: task.Agent.ModelCapabilities, DefaultReasoningEffort: task.Agent.ReasoningEffort}
		snapshot, err := s.conversationModelRunSnapshot(descriptor)
		if err != nil {
			return harness.SnapshotRef{}, err
		}
		return frozenConversationSnapshotRef(task.Agent.ModelKey, task.Agent.ModelIdentity.Fingerprint, snapshot)
	}
	descriptor, err := s.currentConversationModelDescriptor(ctx)
	if err != nil {
		return harness.SnapshotRef{}, err
	}
	version := strings.TrimSpace(descriptor.Identity.Fingerprint)
	if version == "" {
		return harness.SnapshotRef{}, conversationFailure("conflict", "task_model_snapshot_invalid")
	}
	snapshot, err := s.conversationModelRunSnapshot(descriptor)
	if err != nil {
		return harness.SnapshotRef{}, err
	}
	return frozenConversationSnapshotRef(descriptor.Key, version, snapshot)
}

// CompileBackgroundConversationRun is called from the atomic admission
// transaction with facts that were already frozen when the Task was created.
// It performs only deterministic in-memory encoding and never calls a Store,
// Provider, Tool host, clock, or network service while the transaction is held.
func (s *conversationExecutionUseCases) CompileBackgroundConversationRun(ctx context.Context, admission enterpriseconversation.BackgroundRunAdmission) (harness.RunEnvelope, error) {
	if s == nil || s.runCompiler == nil || admission.Task.ID == "" || admission.Run.ID == "" || admission.Message.RunID != admission.Run.ID || admission.Run.ConversationID != admission.Message.ConversationID || admission.Run.BackgroundTask == nil || admission.Run.BackgroundTask.TaskID != admission.Task.ID {
		return harness.RunEnvelope{}, conversationFailure("conflict", "background_run_admission_invalid")
	}
	retryPolicy, err := s.frozenConversationModelRetryPolicy()
	if err != nil {
		return harness.RunEnvelope{}, err
	}
	agent, err := s.backgroundConversationAgentSnapshot(admission.Task)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("freeze Background Conversation Agent: %w", err)
	}
	model, err := s.backgroundConversationModelSnapshot(ctx, admission.Task)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("freeze Background Conversation Model: %w", err)
	}
	tools, err := frozenConversationSnapshotRef("conversation-task-tools", "1", admission.Task.ToolScope)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("freeze Background Conversation Tool catalog: %w", err)
	}
	policy := backgroundConversationRunPolicyV1{
		Execution: s.conversationRunPolicy(admission.Task.Lifecycle), TaskID: admission.Task.ID,
		AgreementRevision: max(1, admission.Task.AgreementRevision), CompletionMode: admission.Task.CompletionMode, Budget: admission.Task.Budget,
	}
	policyRaw, err := json.Marshal(policy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("encode Background Conversation policy: %w", err)
	}
	mode := harness.RunModeBackground
	if admission.Task.DelegationID != "" {
		mode = harness.RunModeDelegated
	}
	var parent *harness.RunReference
	if admission.Task.SourceRunID != "" {
		parent = &harness.RunReference{
			Kind:      harness.RunRelationSource,
			Namespace: enterpriseconversation.RunNamespace,
			ScopeKey:  enterpriseconversation.RunScopeKey(admission.Authority, admission.Task.SourceConversationID),
			RunID:     harness.RunID(admission.Task.SourceRunID),
			EffectID:  harness.EffectID("background-task:" + admission.Task.ID),
		}
	}
	writeScope := admission.Run.WriteScope
	send := agentsdk.ConversationSend{
		ClientMessageID: admission.Run.ClientMessageID, Message: admission.Message.Content, Content: admission.Message.ContentBlocks,
		WriteScope: writeScope, ExecutionAgent: admission.Task.Agent, ExecutionLifecycle: admission.Task.Lifecycle,
	}
	budgetInputs := policy.Execution
	if admission.Task.Budget.MaxSteps > 0 {
		budgetInputs.MaxSteps = admission.Task.Budget.MaxSteps
	}
	if admission.Task.Budget.MaxToolCalls > 0 {
		budgetInputs.MaxToolCalls = admission.Task.Budget.MaxToolCalls
	}
	if admission.Task.Budget.TimeoutSeconds > 0 {
		budgetInputs.RunTimeoutMillis = int64(admission.Task.Budget.TimeoutSeconds) * 1000
	}
	budgetPolicy, err := conversationHarnessBudgetPolicy(budgetInputs, retryPolicy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Background Conversation Harness budget: %w", err)
	}
	specMemoryPolicy, runMemoryPolicy, err := s.conversationHarnessMemoryPolicies(true, agentsdk.AgentMemoryPreference{})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Background Conversation Memory policy: %w", err)
	}
	handlerDigest, err := s.harnessHandlerDigest()
	if err != nil {
		return harness.RunEnvelope{}, err
	}
	return s.runCompiler.Compile(enterpriseconversation.RunCompileRequest{
		RunID: harness.RunID(admission.Run.ID), Mode: mode, ConversationID: admission.Run.ConversationID, Send: send, Authority: admission.Authority,
		Agent: agent, Model: model, ToolCatalog: tools, HandlerDigest: handlerDigest, ReleaseDigest: s.harnessReleaseDigest(), PolicyRevision: string(harness.NewDigest(policyRaw)), Policy: policy, RetryPolicy: retryPolicy, BudgetPolicy: budgetPolicy, BusinessInput: admission.Task, Parent: parent,
		SpecMemoryPolicy: specMemoryPolicy, RunMemoryPolicy: runMemoryPolicy,
	})
}

var _ enterpriseconversation.BackgroundRunEnvelopeCompiler = (*ConversationService)(nil)

func (s *conversationExecutionUseCases) DecideBackgroundRunAdmission(ctx context.Context, request enterpriseconversation.BackgroundRunAdmissionRequest) (enterpriseconversation.BackgroundRunAdmissionDecision, error) {
	if s == nil || s.backgroundAdmission == nil {
		return enterpriseconversation.BackgroundRunAdmissionDecision{}, conversationFailure("unavailable", "background_run_admission_unavailable")
	}
	if request.Task.CompletionMode == agentsdk.ConversationTaskCompletionModeAssessed && request.Task.DelegationID == "" && request.Task.FollowUp == nil {
		if request.Task.Brief == nil {
			return enterpriseconversation.BackgroundRunAdmissionDecision{}, conversationFailure("conflict", "task_completion_schema_invalid")
		}
		completionSchema, err := execution.TaskCompletionDataSchema(*request.Task.Brief)
		if err != nil {
			return enterpriseconversation.BackgroundRunAdmissionDecision{}, fmt.Errorf("compile Background completion schema: %w", err)
		}
		request.CompletionDataSchema = completionSchema
	}
	decision, err := s.backgroundAdmission.Decide(request)
	if err != nil {
		return enterpriseconversation.BackgroundRunAdmissionDecision{}, err
	}
	envelope, err := s.CompileBackgroundConversationRun(ctx, enterpriseconversation.BackgroundRunAdmission{Task: decision.Task, Run: decision.Run, Message: decision.Message, Authority: request.Authority})
	if err != nil {
		return enterpriseconversation.BackgroundRunAdmissionDecision{}, err
	}
	decision.Envelope = envelope
	return decision, nil
}

var _ enterpriseconversation.BackgroundRunAdmissionDecider = (*ConversationService)(nil)

func (s *conversationExecutionUseCases) CompilePeerConversationRun(ctx context.Context, admission enterpriseconversation.PeerRunAdmission) (harness.RunEnvelope, error) {
	if s == nil || s.runCompiler == nil || admission.Peer.ID == "" || admission.Delegation.ID == "" || admission.Run.ID == "" || admission.Message.RunID != admission.Run.ID || admission.Run.ConversationID != admission.Message.ConversationID || admission.Peer.DelegationID != admission.Delegation.ID {
		return harness.RunEnvelope{}, conversationFailure("conflict", "peer_run_admission_invalid")
	}
	retryPolicy, err := s.frozenConversationModelRetryPolicy()
	if err != nil {
		return harness.RunEnvelope{}, err
	}
	var agent harness.SnapshotRef
	var model harness.SnapshotRef
	var tools harness.SnapshotRef
	if admission.Task != nil {
		agent, err = s.backgroundConversationAgentSnapshot(*admission.Task)
		if err == nil {
			model, err = s.backgroundConversationModelSnapshot(ctx, *admission.Task)
		}
		if err == nil {
			tools, err = frozenConversationSnapshotRef("conversation-task-tools", "1", admission.Task.ToolScope)
		}
	} else {
		if admission.Run.Agent != nil {
			agent, err = frozenConversationSnapshotRef(admission.Run.Agent.ID, strconv.FormatInt(admission.Run.Agent.Revision, 10), admission.Run.Agent)
			if err == nil && strings.TrimSpace(admission.Run.Agent.ModelIdentity.Fingerprint) != "" {
				model, err = frozenConversationSnapshotRef(admission.Run.Agent.ModelKey, admission.Run.Agent.ModelIdentity.Fingerprint, struct {
					Key          string                                 `json:"key"`
					Effort       string                                 `json:"reasoning_effort,omitempty"`
					Identity     agentsdk.ConversationModelIdentity     `json:"identity"`
					Capabilities agentsdk.ConversationModelCapabilities `json:"capabilities"`
				}{admission.Run.Agent.ModelKey, admission.Run.Agent.ReasoningEffort, admission.Run.Agent.ModelIdentity, admission.Run.Agent.ModelCapabilities})
			}
			if err == nil {
				tools, err = frozenConversationSnapshotRef("conversation-peer-agent-tools", "1", struct {
					Profile agentsdk.AgentSchema   `json:"profile"`
					Skills  []agentsdk.SkillSchema `json:"skills,omitempty"`
				}{admission.Run.Agent.Profile, admission.Run.Agent.Skills})
			}
		} else {
			agent, err = s.backgroundConversationAgentSnapshot(agentsdk.ConversationTask{})
			if err == nil {
				model, err = s.backgroundConversationModelSnapshot(ctx, agentsdk.ConversationTask{})
			}
			if err == nil {
				tools, err = frozenConversationSnapshotRef("conversation-peer-default-tools", "1", s.options.ToolDefinitions)
			}
		}
	}
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("freeze Peer Conversation spec: %w", err)
	}
	policy := peerConversationRunPolicyV1{Execution: s.conversationRunPolicy(admission.Run.Lifecycle), DelegationID: admission.Delegation.ID, AgreementRevision: admission.Delegation.AgreementRevision}
	if admission.Task != nil {
		policy.TaskID = admission.Task.ID
	}
	policyRaw, err := json.Marshal(policy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("encode Peer Conversation policy: %w", err)
	}
	var parent *harness.RunReference
	parentRunID := admission.Delegation.SourceRunID
	parentConversationID := admission.Delegation.SourceConversationID
	if admission.Peer.Source != nil && admission.Peer.Source.RunID != "" {
		parentRunID = admission.Peer.Source.RunID
		parentConversationID = admission.Peer.Source.ConversationID
	} else if admission.Peer.AfterRunID != "" {
		parentRunID = admission.Peer.AfterRunID
		parentConversationID = admission.Peer.ConversationID
	}
	if parentRunID != "" {
		parent = &harness.RunReference{
			Kind:      harness.RunRelationSource,
			Namespace: enterpriseconversation.RunNamespace,
			ScopeKey:  enterpriseconversation.RunScopeKey(admission.Authority, parentConversationID),
			RunID:     harness.RunID(parentRunID),
			EffectID:  harness.EffectID("peer-message:" + admission.Peer.ID),
		}
	}
	send := agentsdk.ConversationSend{
		ClientMessageID: admission.Run.ClientMessageID, Message: admission.Message.Content, Content: admission.Message.ContentBlocks,
		WriteScope: admission.Run.WriteScope, ExecutionAgent: admission.Run.Agent, ExecutionLifecycle: admission.Run.Lifecycle,
	}
	budgetPolicy, err := conversationHarnessBudgetPolicy(policy.Execution, retryPolicy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Peer Conversation Harness budget: %w", err)
	}
	specMemoryPolicy, runMemoryPolicy, err := s.conversationHarnessMemoryPolicies(true, agentsdk.AgentMemoryPreference{})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Peer Conversation Memory policy: %w", err)
	}
	handlerDigest, err := s.harnessHandlerDigest()
	if err != nil {
		return harness.RunEnvelope{}, err
	}
	return s.runCompiler.Compile(enterpriseconversation.RunCompileRequest{
		RunID: harness.RunID(admission.Run.ID), Mode: harness.RunModeDelegated, ConversationID: admission.Run.ConversationID, Send: send, Authority: admission.Authority,
		Agent: agent, Model: model, ToolCatalog: tools, HandlerDigest: handlerDigest, ReleaseDigest: s.harnessReleaseDigest(), PolicyRevision: string(harness.NewDigest(policyRaw)), Policy: policy, RetryPolicy: retryPolicy, BudgetPolicy: budgetPolicy,
		SpecMemoryPolicy: specMemoryPolicy, RunMemoryPolicy: runMemoryPolicy, BusinessInput: struct {
			Delegation agentsdk.ConversationDelegation   `json:"delegation"`
			Peer       agentsdk.ConversationAgentMessage `json:"peer"`
		}{admission.Delegation, admission.Peer}, Parent: parent,
	})
}

var _ enterpriseconversation.PeerRunEnvelopeCompiler = (*ConversationService)(nil)

func (s *conversationExecutionUseCases) harnessHandlerDigest() (harness.Digest, error) {
	if s == nil || !s.handlerDigest.Valid() {
		return "", conversationFailure("unavailable", "harness_handler_registry_unavailable")
	}
	return s.handlerDigest, nil
}

func (s *conversationExecutionUseCases) harnessReleaseDigest() harness.Digest {
	if s != nil && s.options.ReleaseDigest.Valid() {
		return s.options.ReleaseDigest
	}
	return harness.DevelopmentReleaseDigest()
}

func (s *conversationExecutionUseCases) DecidePeerRunAdmission(ctx context.Context, request enterpriseconversation.PeerRunAdmissionRequest) (enterpriseconversation.PeerRunAdmissionDecision, error) {
	if s == nil || s.peerAdmission == nil {
		return enterpriseconversation.PeerRunAdmissionDecision{}, conversationFailure("unavailable", "peer_run_admission_unavailable")
	}
	decision, err := s.peerAdmission.Decide(request)
	if err != nil {
		return enterpriseconversation.PeerRunAdmissionDecision{}, err
	}
	envelope, err := s.CompilePeerConversationRun(ctx, enterpriseconversation.PeerRunAdmission{
		Delegation: decision.Delegation, Peer: request.Peer, Task: decision.Task, Run: decision.Run, Message: decision.Message, Authority: request.Authority,
	})
	if err != nil {
		return enterpriseconversation.PeerRunAdmissionDecision{}, err
	}
	decision.Envelope = envelope
	return decision, nil
}

var _ enterpriseconversation.PeerRunAdmissionDecider = (*ConversationService)(nil)
