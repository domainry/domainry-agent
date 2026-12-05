package application

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-foundation/logging"
	"go.uber.org/zap"
)

type conversationLifecycleBinding struct {
	extension   agentsdk.ConversationLifecycleExtension
	snapshot    agentsdk.ConversationLifecycleExtensionSnapshot
	stages      map[agentsdk.ConversationLifecycleStage]bool
	criticality harness.ExtensionCriticality
	determinism harness.ExtensionDeterminism
}

// ConversationLifecyclePolicyRegistration and
// ConversationLifecycleObserverRegistration are deliberately separate. The
// SDK extension interface is only the host callback shape; registration here
// freezes the role and the control-plane contract used by this Runtime.
type ConversationLifecyclePolicyRegistration struct {
	Extension   agentsdk.ConversationLifecycleExtension
	Criticality harness.ExtensionCriticality
	Determinism harness.ExtensionDeterminism
}

type ConversationLifecycleObserverRegistration struct {
	Extension   agentsdk.ConversationLifecycleExtension
	Criticality harness.ExtensionCriticality
	Determinism harness.ExtensionDeterminism
}

type ConversationLifecycleRegistrationContract struct {
	Criticality harness.ExtensionCriticality
	Determinism harness.ExtensionDeterminism
}

// ConversationLifecycleContractProvider is required at the module-host
// boundary because the older SDK callback shape does not carry criticality or
// determinism. Assembly refuses to guess either property.
type ConversationLifecycleContractProvider interface {
	ConversationLifecycleRegistrationContract() ConversationLifecycleRegistrationContract
}

func ClassifyConversationLifecycleRegistrations(extensions []agentsdk.ConversationLifecycleExtension) ([]ConversationLifecyclePolicyRegistration, []ConversationLifecycleObserverRegistration, error) {
	policies := make([]ConversationLifecyclePolicyRegistration, 0, len(extensions))
	observers := make([]ConversationLifecycleObserverRegistration, 0, len(extensions))
	for _, extension := range extensions {
		definition, err := conversationLifecycleDefinition(extension)
		if err != nil {
			return nil, nil, err
		}
		provider, ok := extension.(ConversationLifecycleContractProvider)
		if !ok {
			return nil, nil, fmt.Errorf("conversation lifecycle extension %q must declare criticality and determinism", definition.Key)
		}
		contract := provider.ConversationLifecycleRegistrationContract()
		switch definition.Kind {
		case agentsdk.ConversationLifecycleKindPolicy:
			policies = append(policies, ConversationLifecyclePolicyRegistration{Extension: extension, Criticality: contract.Criticality, Determinism: contract.Determinism})
		case agentsdk.ConversationLifecycleKindObserver:
			observers = append(observers, ConversationLifecycleObserverRegistration{Extension: extension, Criticality: contract.Criticality, Determinism: contract.Determinism})
		default:
			return nil, nil, fmt.Errorf("conversation lifecycle extension %q has invalid role", definition.Key)
		}
	}
	return policies, observers, nil
}

type conversationLifecycleDiagnostic struct {
	ExtensionKey string
	Stage        agentsdk.ConversationLifecycleStage
	Code         string
	OccurredAt   time.Time
}

// conversationLifecycleDiagnosticQueue is a bounded, sanitized diagnostic
// sink. It never stores callback error text or event payloads.
type conversationLifecycleDiagnosticQueue struct {
	mu       sync.Mutex
	capacity int
	items    []conversationLifecycleDiagnostic
}

func newConversationLifecycleDiagnosticQueue(capacity int) *conversationLifecycleDiagnosticQueue {
	return &conversationLifecycleDiagnosticQueue{capacity: capacity}
}

func (queue *conversationLifecycleDiagnosticQueue) record(value conversationLifecycleDiagnostic) error {
	if queue == nil || queue.capacity < 1 || queue.capacity > 4096 || value.ExtensionKey == "" || value.Stage == "" || value.Code == "" || value.OccurredAt.IsZero() {
		return fmt.Errorf("invalid conversation lifecycle diagnostic")
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	queue.items = append(queue.items, value)
	if len(queue.items) > queue.capacity {
		queue.items = append([]conversationLifecycleDiagnostic(nil), queue.items[len(queue.items)-queue.capacity:]...)
	}
	return nil
}

func (queue *conversationLifecycleDiagnosticQueue) snapshot() []conversationLifecycleDiagnostic {
	if queue == nil {
		return nil
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return append([]conversationLifecycleDiagnostic(nil), queue.items...)
}

type conversationLifecycleContextLimitKey struct{}

func conversationLifecycleDefinition(extension agentsdk.ConversationLifecycleExtension) (definition agentsdk.ConversationLifecycleExtensionDefinition, err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("conversation lifecycle definition panicked")
		}
	}()
	if extension == nil {
		return definition, fmt.Errorf("conversation lifecycle extension is required")
	}
	return extension.ConversationLifecycleDefinition(), nil
}

func conversationLifecyclePolicyStage(stage agentsdk.ConversationLifecycleStage) bool {
	switch stage {
	case agentsdk.ConversationLifecycleInputAdmitting,
		agentsdk.ConversationLifecycleContextAssembling,
		agentsdk.ConversationLifecycleContextCompacting,
		agentsdk.ConversationLifecycleModelRequest,
		agentsdk.ConversationLifecycleModelFailed,
		agentsdk.ConversationLifecycleToolBefore:
		return true
	default:
		return false
	}
}

func conversationLifecycleObserverStage(stage agentsdk.ConversationLifecycleStage) bool {
	switch stage {
	case agentsdk.ConversationLifecycleInputReceived,
		agentsdk.ConversationLifecycleModelCompleted,
		agentsdk.ConversationLifecycleModelRetry,
		agentsdk.ConversationLifecycleToolCompleted,
		agentsdk.ConversationLifecycleToolFailed,
		agentsdk.ConversationLifecycleRunFinished,
		agentsdk.ConversationLifecycleTaskFinished:
		return true
	default:
		return false
	}
}

func prepareConversationLifecycle(policies []ConversationLifecyclePolicyRegistration, observers []ConversationLifecycleObserverRegistration) ([]conversationLifecycleBinding, []conversationLifecycleBinding, *agentsdk.ConversationLifecycleManifest, error) {
	if len(policies) == 0 && len(observers) == 0 {
		return nil, nil, nil, nil
	}
	if len(policies)+len(observers) > 64 {
		return nil, nil, nil, fmt.Errorf("too many conversation lifecycle extensions")
	}
	policyBindings := make([]conversationLifecycleBinding, 0, len(policies))
	observerBindings := make([]conversationLifecycleBinding, 0, len(observers))
	keys := map[string]bool{}
	compile := func(extension agentsdk.ConversationLifecycleExtension, expectedKind string, criticality harness.ExtensionCriticality, determinism harness.ExtensionDeterminism) (conversationLifecycleBinding, error) {
		definition, err := conversationLifecycleDefinition(extension)
		if err != nil {
			return conversationLifecycleBinding{}, err
		}
		if !conversationKey(definition.Key) || !conversationText(definition.Version, 128, true) || strings.TrimSpace(definition.Version) != definition.Version || !conversationText(definition.ConfigurationVersion, 128, true) || strings.TrimSpace(definition.ConfigurationVersion) != definition.ConfigurationVersion || definition.Order < 0 || definition.Order > 1_000_000 || keys[definition.Key] {
			return conversationLifecycleBinding{}, fmt.Errorf("invalid conversation lifecycle extension definition")
		}
		if definition.Kind != expectedKind {
			return conversationLifecycleBinding{}, fmt.Errorf("conversation lifecycle extension %q registered under the wrong role", definition.Key)
		}
		if expectedKind == agentsdk.ConversationLifecycleKindPolicy && (definition.FailureMode != agentsdk.ConversationLifecycleFailureFailClosed || criticality != harness.ExtensionCriticalityCritical || determinism != harness.ExtensionDeterministic) {
			return conversationLifecycleBinding{}, fmt.Errorf("conversation lifecycle Policy %q must be critical, deterministic and fail closed", definition.Key)
		}
		// Critical audit/publication/projection work belongs in an atomic Commit
		// participant or the typed Effect Observer pipeline. This legacy event
		// observer is deliberately diagnostic-only and cannot fail an operation.
		if expectedKind == agentsdk.ConversationLifecycleKindObserver && (definition.FailureMode != agentsdk.ConversationLifecycleFailureContinue || criticality != harness.ExtensionCriticalityNonCritical || determinism != harness.ExtensionDeterministic && determinism != harness.ExtensionIdempotent) {
			return conversationLifecycleBinding{}, fmt.Errorf("conversation lifecycle Observer %q must be non-critical, record-only and deterministic or idempotent", definition.Key)
		}
		if len(definition.Stages) == 0 || len(definition.Stages) > 16 {
			return conversationLifecycleBinding{}, fmt.Errorf("conversation lifecycle stages are required")
		}
		stages := make(map[agentsdk.ConversationLifecycleStage]bool, len(definition.Stages))
		canonical := append([]agentsdk.ConversationLifecycleStage(nil), definition.Stages...)
		for _, stage := range canonical {
			valid := expectedKind == agentsdk.ConversationLifecycleKindPolicy && conversationLifecyclePolicyStage(stage) || expectedKind == agentsdk.ConversationLifecycleKindObserver && conversationLifecycleObserverStage(stage)
			if !valid || stages[stage] {
				return conversationLifecycleBinding{}, fmt.Errorf("conversation lifecycle extension %q has a stage outside its role", definition.Key)
			}
			stages[stage] = true
		}
		sort.Slice(canonical, func(i, j int) bool { return canonical[i] < canonical[j] })
		keys[definition.Key] = true
		return conversationLifecycleBinding{extension: extension, stages: stages, criticality: criticality, determinism: determinism, snapshot: agentsdk.ConversationLifecycleExtensionSnapshot{
			Key: definition.Key, Version: definition.Version, ConfigurationVersion: definition.ConfigurationVersion,
			Order: definition.Order, Kind: definition.Kind, FailureMode: definition.FailureMode, Stages: canonical,
		}}, nil
	}
	for _, registration := range append([]ConversationLifecyclePolicyRegistration(nil), policies...) {
		binding, err := compile(registration.Extension, agentsdk.ConversationLifecycleKindPolicy, registration.Criticality, registration.Determinism)
		if err != nil {
			return nil, nil, nil, err
		}
		policyBindings = append(policyBindings, binding)
	}
	for _, registration := range append([]ConversationLifecycleObserverRegistration(nil), observers...) {
		binding, err := compile(registration.Extension, agentsdk.ConversationLifecycleKindObserver, registration.Criticality, registration.Determinism)
		if err != nil {
			return nil, nil, nil, err
		}
		observerBindings = append(observerBindings, binding)
	}
	less := func(bindings []conversationLifecycleBinding, i, j int) bool {
		if bindings[i].snapshot.Order != bindings[j].snapshot.Order {
			return bindings[i].snapshot.Order < bindings[j].snapshot.Order
		}
		return bindings[i].snapshot.Key < bindings[j].snapshot.Key
	}
	sort.Slice(policyBindings, func(i, j int) bool { return less(policyBindings, i, j) })
	sort.Slice(observerBindings, func(i, j int) bool { return less(observerBindings, i, j) })
	bindings := append(append(make([]conversationLifecycleBinding, 0, len(policyBindings)+len(observerBindings)), policyBindings...), observerBindings...)
	sort.Slice(bindings, func(i, j int) bool { return less(bindings, i, j) })
	manifest := &agentsdk.ConversationLifecycleManifest{ContractVersion: agentsdk.ConversationLifecycleContractVersion, Extensions: make([]agentsdk.ConversationLifecycleExtensionSnapshot, len(bindings))}
	type extensionContract struct {
		Key         string
		Criticality harness.ExtensionCriticality
		Determinism harness.ExtensionDeterminism
	}
	contracts := make([]extensionContract, len(bindings))
	for index := range bindings {
		manifest.Extensions[index] = bindings[index].snapshot
		contracts[index] = extensionContract{Key: bindings[index].snapshot.Key, Criticality: bindings[index].criticality, Determinism: bindings[index].determinism}
	}
	manifest.Digest = mustConversationDigest(struct {
		ContractVersion string
		Extensions      []agentsdk.ConversationLifecycleExtensionSnapshot
		Contracts       []extensionContract
	}{manifest.ContractVersion, manifest.Extensions, contracts})
	return policyBindings, observerBindings, manifest, nil
}

func cloneConversationLifecycleManifest(in *agentsdk.ConversationLifecycleManifest) *agentsdk.ConversationLifecycleManifest {
	if in == nil {
		return nil
	}
	out := *in
	out.Extensions = append([]agentsdk.ConversationLifecycleExtensionSnapshot(nil), in.Extensions...)
	for index := range out.Extensions {
		out.Extensions[index].Stages = append([]agentsdk.ConversationLifecycleStage(nil), in.Extensions[index].Stages...)
	}
	return &out
}

func cloneConversationLifecycleEvent(in agentsdk.ConversationLifecycleEvent) (agentsdk.ConversationLifecycleEvent, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return agentsdk.ConversationLifecycleEvent{}, fmt.Errorf("encode conversation lifecycle event: %w", err)
	}
	var out agentsdk.ConversationLifecycleEvent
	if err = json.Unmarshal(raw, &out); err != nil {
		return agentsdk.ConversationLifecycleEvent{}, fmt.Errorf("decode conversation lifecycle event clone: %w", err)
	}
	return out, nil
}

func emptyConversationLifecycleDecision(in agentsdk.ConversationLifecycleDecision) bool {
	return len(in.PlanningInstructions) == 0 && in.ContextLimitBytes == 0 && in.Retry == nil
}

func validateConversationLifecycleDecision(stage agentsdk.ConversationLifecycleStage, in agentsdk.ConversationLifecycleDecision) error {
	// PlanningInstructions expand trusted prompt content and therefore are not a
	// narrowing decision. Policies may only lower context/retry capabilities.
	if len(in.PlanningInstructions) > 0 || in.ContextLimitBytes != 0 && stage != agentsdk.ConversationLifecycleContextCompacting || in.Retry != nil && stage != agentsdk.ConversationLifecycleModelFailed {
		return fmt.Errorf("conversation lifecycle decision is not valid for stage")
	}
	if in.ContextLimitBytes != 0 && in.ContextLimitBytes < 4096 || in.ContextLimitBytes > 64*1024*1024 {
		return fmt.Errorf("invalid conversation lifecycle context decision")
	}
	if retry := in.Retry; retry != nil {
		if retry.MaxAttempts < 0 || retry.MaxAttempts > 8 || retry.DelayMilliseconds < 0 || retry.DelayMilliseconds > (5*time.Minute).Milliseconds() {
			return fmt.Errorf("invalid conversation lifecycle retry decision")
		}
	}
	return nil
}

func mergeConversationLifecycleDecision(total *agentsdk.ConversationLifecycleDecision, next agentsdk.ConversationLifecycleDecision) {
	if next.ContextLimitBytes > 0 && (total.ContextLimitBytes == 0 || next.ContextLimitBytes < total.ContextLimitBytes) {
		total.ContextLimitBytes = next.ContextLimitBytes
	}
	if next.Retry != nil {
		if total.Retry == nil {
			total.Retry = &agentsdk.ConversationLifecycleRetryDecision{Retry: true}
		}
		if !next.Retry.Retry {
			total.Retry.Retry = false
		}
		if next.Retry.MaxAttempts > 0 && (total.Retry.MaxAttempts == 0 || next.Retry.MaxAttempts < total.Retry.MaxAttempts) {
			total.Retry.MaxAttempts = next.Retry.MaxAttempts
		}
		if next.Retry.DelayMilliseconds > total.Retry.DelayMilliseconds {
			total.Retry.DelayMilliseconds = next.Retry.DelayMilliseconds
		}
	}
}

func invokeConversationLifecycle(extension agentsdk.ConversationLifecycleExtension, ctx context.Context, event agentsdk.ConversationLifecycleEvent) (decision agentsdk.ConversationLifecycleDecision, err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("conversation lifecycle extension panicked")
		}
	}()
	return extension.HandleConversationLifecycle(ctx, event)
}

func (s *conversationExecutionUseCases) prepareConversationLifecycleEvent(event agentsdk.ConversationLifecycleEvent) agentsdk.ConversationLifecycleEvent {
	event.ContractVersion = agentsdk.ConversationLifecycleContractVersion
	event.Manifest = cloneConversationLifecycleManifest(s.lifecycleManifest)
	if event.EventID == "" {
		event.EventID = "lifecycle_" + mustConversationDigest([]any{event.Stage, event.Authority.RuntimeID, event.Authority.TenantID, event.Authority.UserID, event.ConversationID, event.RunID, event.TaskID, event.RunAttempt, event.Step, event.ModelAttempt, event.ToolCallID, event.Input})[:32]
	}
	event.OccurredAt = time.Now().UTC()
	return event
}

func (s *conversationExecutionUseCases) evaluateConversationLifecyclePolicies(ctx context.Context, event agentsdk.ConversationLifecycleEvent) (agentsdk.ConversationLifecycleDecision, error) {
	var out agentsdk.ConversationLifecycleDecision
	if len(s.lifecyclePolicies) == 0 {
		return out, nil
	}
	if !conversationLifecyclePolicyStage(event.Stage) {
		return out, fmt.Errorf("conversation lifecycle stage %q is not a Policy stage", event.Stage)
	}
	event = s.prepareConversationLifecycleEvent(event)
	for _, binding := range s.lifecyclePolicies {
		if !binding.stages[event.Stage] {
			continue
		}
		owned, err := cloneConversationLifecycleEvent(event)
		var decision agentsdk.ConversationLifecycleDecision
		if err == nil {
			decision, err = invokeConversationLifecycle(binding.extension, ctx, owned)
		}
		if err == nil {
			err = validateConversationLifecycleDecision(event.Stage, decision)
		}
		if err != nil {
			return out, conversationFailure("unavailable", "lifecycle_extension_failed")
		}
		mergeConversationLifecycleDecision(&out, decision)
	}
	return out, nil
}

func (s *conversationExecutionUseCases) observeConversationLifecycle(ctx context.Context, event agentsdk.ConversationLifecycleEvent) {
	if len(s.lifecycleObservers) == 0 {
		return
	}
	if !conversationLifecycleObserverStage(event.Stage) {
		recordConversationLifecycleObserverFailure(ctx, fmt.Errorf("conversation lifecycle stage %q is not an Observer stage", event.Stage))
		return
	}
	event = s.prepareConversationLifecycleEvent(event)
	for _, binding := range s.lifecycleObservers {
		if !binding.stages[event.Stage] {
			continue
		}
		owned, err := cloneConversationLifecycleEvent(event)
		var decision agentsdk.ConversationLifecycleDecision
		if err == nil {
			decision, err = invokeConversationLifecycle(binding.extension, ctx, owned)
		}
		if err == nil && !emptyConversationLifecycleDecision(decision) {
			err = fmt.Errorf("conversation lifecycle Observer returned a decision")
		}
		if err == nil {
			continue
		}
		diagnostic := conversationLifecycleDiagnostic{ExtensionKey: binding.snapshot.Key, Stage: event.Stage, Code: "observer_failed", OccurredAt: time.Now().UTC()}
		if recordErr := s.lifecycleDiagnostics.record(diagnostic); recordErr != nil {
			recordConversationLifecycleObserverFailure(ctx, fmt.Errorf("record Observer diagnostic: %w", recordErr))
		}
		logging.FromContext(ctx).Warn("conversation_lifecycle_observer_failed", zap.String("extension", binding.snapshot.Key), zap.String("stage", string(event.Stage)), zap.String("error_code", diagnostic.Code))
	}
}

func (s *conversationExecutionUseCases) selectConversationLifecycle(frozen *agentsdk.ConversationLifecycleManifest) error {
	if frozen == nil && s.lifecycleManifest == nil {
		return nil
	}
	if frozen == nil || s.lifecycleManifest == nil || frozen.ContractVersion != agentsdk.ConversationLifecycleContractVersion || frozen.Digest == "" || frozen.Digest != s.lifecycleManifest.Digest || mustConversationDigest(frozen.Extensions) != mustConversationDigest(s.lifecycleManifest.Extensions) {
		return conversationFailure("conflict", "lifecycle_changed")
	}
	return nil
}

func conversationLifecycleEventForClaim(claim persistence.ConversationClaim, stage agentsdk.ConversationLifecycleStage) agentsdk.ConversationLifecycleEvent {
	event := agentsdk.ConversationLifecycleEvent{
		Stage: stage, Authority: claim.Authority, ConversationID: claim.Run.ConversationID,
		RunID: claim.Run.ID, RunAttempt: claim.Run.Attempt, Step: -1,
	}
	if claim.Run.BackgroundTask != nil {
		event.TaskID = claim.Run.BackgroundTask.TaskID
	}
	return event
}

func conversationLifecycleModelPurpose(step int) string {
	if step == -1 {
		return "reply"
	}
	if step == conversationPlanningModelStep {
		return "planning"
	}
	if step == conversationMemoryCandidateModelStep {
		return "memory"
	}
	if step < -1 {
		return "summary"
	}
	return "execution"
}

func (s *conversationExecutionUseCases) conversationLifecycleModelKey(ctx context.Context) string {
	descriptor, err := s.currentConversationModelDescriptor(ctx)
	if err != nil {
		return ""
	}
	return descriptor.Key
}

func (s *conversationExecutionUseCases) dispatchConversationModelRequestLifecycle(ctx context.Context, claim persistence.ConversationClaim, attempt agentsdk.ConversationModelAttempt, request *agentsdk.ConversationModelRequest, stepRequest *agentsdk.ConversationStepRequest) error {
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleModelRequest)
	event.Step = attempt.Step
	event.ModelAttempt = attempt.Number
	event.Purpose = conversationLifecycleModelPurpose(attempt.Step)
	event.ModelRequest = request
	event.StepRequest = stepRequest
	event.ModelKey = s.conversationLifecycleModelKey(ctx)
	_, err := s.evaluateConversationLifecyclePolicies(ctx, event)
	return err
}

func (s *conversationExecutionUseCases) dispatchConversationModelCompletedLifecycle(ctx context.Context, claim persistence.ConversationClaim, attempt agentsdk.ConversationModelAttempt, model string, usage map[string]any) {
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleModelCompleted)
	event.Step = attempt.Step
	event.ModelAttempt = attempt.Number
	event.Purpose = conversationLifecycleModelPurpose(attempt.Step)
	event.ModelKey = s.conversationLifecycleModelKey(ctx)
	event.Outcome = &agentsdk.ConversationLifecycleOutcome{Status: "completed", Model: model, Usage: usage}
	s.observeConversationLifecycle(ctx, event)
}

func (s *conversationExecutionUseCases) dispatchConversationInputReceivedLifecycle(ctx context.Context, run agentsdk.ConversationRun, authority agentsdk.ConversationAuthority, input agentsdk.ConversationLifecycleInput) {
	claim := persistence.ConversationClaim{Authority: authority, Run: run}
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleInputReceived)
	event.Input = &input
	s.observeConversationLifecycle(ctx, event)
}

func (s *conversationExecutionUseCases) dispatchConversationToolBeforeLifecycle(ctx context.Context, claim persistence.ConversationClaim, step persistence.ConversationExecutionStep, call agentsdk.ConversationToolCall, definition agentsdk.ConversationToolDefinition) error {
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleToolBefore)
	event.Step = step.Number
	event.ToolCallID = call.ID
	event.ToolKey = call.Name
	event.ToolCall = &call
	event.ToolDefinition = &definition
	event.StepRequest = &step.Input
	_, err := s.evaluateConversationLifecyclePolicies(ctx, event)
	return err
}

func (s *conversationExecutionUseCases) dispatchConversationToolResultLifecycle(ctx context.Context, claim persistence.ConversationClaim, step persistence.ConversationExecutionStep, call agentsdk.ConversationToolCall, definition agentsdk.ConversationToolDefinition, result agentsdk.ConversationToolResult) {
	stage := agentsdk.ConversationLifecycleToolCompleted
	if result.Status != "completed" {
		stage = agentsdk.ConversationLifecycleToolFailed
	}
	event := conversationLifecycleEventForClaim(claim, stage)
	event.Step = step.Number
	event.ToolCallID = call.ID
	event.ToolKey = call.Name
	event.ToolCall = &call
	event.ToolDefinition = &definition
	event.ToolResult = &result
	event.Outcome = &agentsdk.ConversationLifecycleOutcome{Status: result.Status, ErrorCode: result.ErrorCode}
	s.observeConversationLifecycle(ctx, event)
}

func (s *conversationExecutionUseCases) dispatchConversationTerminalLifecycle(ctx context.Context, run agentsdk.ConversationRun, authority agentsdk.ConversationAuthority) {
	if s.selectConversationLifecycle(run.Lifecycle) != nil {
		return
	}
	claim := persistence.ConversationClaim{Authority: authority, Run: run}
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleRunFinished)
	event.Outcome = &agentsdk.ConversationLifecycleOutcome{Status: run.Status, ErrorCode: run.ErrorCode, Model: run.Model, Usage: run.Usage}
	s.observeConversationLifecycle(ctx, event)
	if event.TaskID == "" {
		return
	}
	event.Stage = agentsdk.ConversationLifecycleTaskFinished
	event.EventID = ""
	if tasks := s.repositoryCapabilities().tasks.reads; tasks != nil {
		if task, err := tasks.ConversationTask(ctx, event.TaskID, authority); err == nil {
			event.Outcome = &agentsdk.ConversationLifecycleOutcome{Status: task.Status, ErrorCode: task.ErrorCode, Model: run.Model, Usage: run.Usage}
		} else {
			logging.RecordFailure(ctx, "conversation_lifecycle_task_read_failed", err, logging.Failure{Stage: "lifecycle_task_finished", Dependency: "conversation_repository"})
		}
	}
	s.observeConversationLifecycle(ctx, event)
}

func (s *conversationExecutionUseCases) dispatchConversationQueuedTaskFinishedLifecycle(ctx context.Context, task agentsdk.ConversationTask, authority agentsdk.ConversationAuthority) {
	if s.selectConversationLifecycle(task.Lifecycle) != nil {
		return
	}
	event := agentsdk.ConversationLifecycleEvent{
		Stage: agentsdk.ConversationLifecycleTaskFinished, Authority: authority, ConversationID: conversationTaskExecutionConversation(task),
		TaskID: task.ID, Step: -1, Outcome: &agentsdk.ConversationLifecycleOutcome{Status: task.Status, ErrorCode: task.ErrorCode},
	}
	s.observeConversationLifecycle(ctx, event)
}

func recordConversationLifecycleObserverFailure(ctx context.Context, err error) {
	logging.RecordFailure(ctx, "conversation_lifecycle_observer_failed", err, logging.Failure{Stage: "lifecycle_observer", Dependency: "lifecycle_extension"})
}

func (s *conversationExecutionUseCases) applyConversationContextLifecycle(ctx context.Context, claim persistence.ConversationClaim, input agentsdk.ConversationModelRequest) (agentsdk.ConversationModelRequest, error) {
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleContextAssembling)
	event.Purpose = input.Purpose
	event.ModelKey = s.conversationLifecycleModelKey(ctx)
	event.ModelRequest = &input
	_, err := s.evaluateConversationLifecyclePolicies(ctx, event)
	if err != nil {
		return input, err
	}
	return input, nil
}

func (s *conversationExecutionUseCases) applyConversationContextLimitLifecycle(ctx context.Context, claim persistence.ConversationClaim) (context.Context, error) {
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleContextCompacting)
	event.ModelKey = s.conversationLifecycleModelKey(ctx)
	decision, err := s.evaluateConversationLifecyclePolicies(ctx, event)
	if err != nil {
		return ctx, err
	}
	if decision.ContextLimitBytes == 0 {
		return ctx, nil
	}
	return context.WithValue(ctx, conversationLifecycleContextLimitKey{}, min(s.conversationContextLimit(ctx), decision.ContextLimitBytes)), nil
}
