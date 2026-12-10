package application

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

// conversationToolRegistrationCatalog is the startup-frozen executable Tool
// publication. Runtime catalog evaluation may return an authorized subset, but
// it cannot introduce a new Tool identity or mutate a registered contract.
type conversationToolRegistrationCatalog struct {
	definitions []agentsdk.ConversationToolDefinition
	byKey       map[string]agentsdk.ConversationToolDefinition
	protocols   *conversationToolProtocolRegistry
}

type conversationToolEffectAuthorizer struct {
	service conversationToolEffectAuthorizationDependencies
}

type conversationToolEffectAuthorizationDependencies interface {
	bindConversationToolEffectClaim(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolRequest, error)
	bindConversationToolEffectClaims(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolRequest, error)
	conversationOptions() ConversationOptions
	conversationToolAvailable(context.Context, agentsdk.ConversationAuthority, string) (bool, error)
}

func (authorizer conversationToolEffectAuthorizer) AuthorizeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	if authorizer.service == nil || authorizer.service.conversationOptions().ToolHost == nil {
		return agentsdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "tool_host_unavailable")
	}
	bound, err := authorizer.service.bindConversationToolEffectClaim(ctx, request)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	authorization, err := authorizer.service.conversationOptions().ToolHost.AuthorizeConversationTool(ctx, bound)
	if err != nil || !authorization.Granted {
		return authorization, err
	}
	available, err := authorizer.service.conversationToolAvailable(ctx, bound.Authority, bound.Definition.Key)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	if !available {
		return agentsdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "tool_unavailable")
	}
	return authorization, nil
}

type conversationToolEffectBatchAuthorizer struct {
	conversationToolEffectAuthorizer
	batch enterpriseconversation.ToolBatchAuthorizer
}

func (authorizer conversationToolEffectBatchAuthorizer) AuthorizeConversationTools(ctx context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	bound, err := authorizer.service.bindConversationToolEffectClaims(ctx, requests)
	if err != nil {
		return nil, nil, err
	}
	authorizations, itemErrors, err := authorizer.batch.AuthorizeConversationTools(ctx, bound)
	if err != nil || len(requests) == 0 {
		return authorizations, itemErrors, err
	}
	first := bound[0]
	for _, request := range bound[1:] {
		if request.Definition.Key != first.Definition.Key || request.Authority != first.Authority {
			return nil, nil, conversationFailure("bad_request", "tool_batch_invalid")
		}
	}
	available, err := authorizer.service.conversationToolAvailable(ctx, first.Authority, first.Definition.Key)
	if err != nil {
		return nil, nil, err
	}
	if !available {
		return nil, nil, conversationFailure("unavailable", "tool_unavailable")
	}
	return authorizations, itemErrors, nil
}

func (s *conversationToolUseCases) conversationToolEffectAuthorizer() agentsdk.ConversationToolAuthorizer {
	base := conversationToolEffectAuthorizer{service: s}
	if batch, ok := s.options.ToolHost.(enterpriseconversation.ToolBatchAuthorizer); ok {
		return conversationToolEffectBatchAuthorizer{conversationToolEffectAuthorizer: base, batch: batch}
	}
	return base
}

// bindConversationToolEffectClaim keeps worker ownership out of immutable
// Effect input. LeaseOwner/Fence identify the current durable claim, so they
// are injected only at the last application boundary before a host call.
func (s *conversationToolUseCases) bindConversationToolEffectClaim(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolRequest, error) {
	if s == nil || s.options.ToolHost == nil {
		return agentsdk.ConversationToolRequest{}, conversationFailure("unavailable", "tool_host_unavailable")
	}
	if request.LeaseOwner != "" || request.Fence != 0 {
		return agentsdk.ConversationToolRequest{}, conversationFailure("conflict", "effect_scope_invalid")
	}
	claim, ok := conversationEffectClaim(ctx)
	if !ok || claim.Run.ID != request.RunID || claim.Run.ConversationID != request.ConversationID || claim.Authority != request.Authority {
		return agentsdk.ConversationToolRequest{}, conversationFailure("conflict", "run_changed")
	}
	request.LeaseOwner, request.Fence = claim.Owner, claim.Fence
	return request, nil
}

func (s *conversationToolUseCases) bindConversationToolEffectClaims(ctx context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolRequest, error) {
	bound := make([]agentsdk.ConversationToolRequest, len(requests))
	for index, request := range requests {
		value, err := s.bindConversationToolEffectClaim(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("bind Conversation Tool Effect claim at index %d: %w", index, err)
		}
		bound[index] = value
	}
	return bound, nil
}

type conversationClaimBoundToolHost struct {
	service conversationClaimBoundToolDependencies
}

type conversationClaimBoundToolDependencies interface {
	appendConversationRunProgress(context.Context, persistence.ConversationClaim, string, string, string, string, string, string) error
	bindConversationToolEffectClaim(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolRequest, error)
	bindConversationToolEffectClaims(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolRequest, error)
	conversationOptions() ConversationOptions
	conversationRepository() persistence.ConversationRepository
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

func (host conversationClaimBoundToolHost) ConversationTools(ctx context.Context, authority agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return host.service.conversationOptions().ToolHost.ConversationTools(ctx, authority)
}

func (host conversationClaimBoundToolHost) AuthorizeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	bound, err := host.service.bindConversationToolEffectClaim(ctx, request)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	return host.service.conversationOptions().ToolHost.AuthorizeConversationTool(ctx, bound)
}

func (host conversationClaimBoundToolHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	bound, err := host.service.bindConversationToolEffectClaim(ctx, request)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	callCtx, cancel := host.service.externalCallContext(ctx, time.Duration(bound.Definition.TimeoutMillis)*time.Millisecond)
	defer cancel()
	progressCtx, tracker := host.progressContext(callCtx, bound)
	result, invokeErr := host.service.conversationOptions().ToolHost.InvokeConversationTool(progressCtx, bound)
	if callCtx.Err() != nil && ctx.Err() == nil {
		invokeErr = errors.Join(invokeErr, callCtx.Err())
	}
	if invokeErr == nil && result.Status == "completed" && tracker != nil && !tracker.complete() {
		return agentsdk.ConversationToolResult{Status: "failed", ErrorCode: "tool_progress_incomplete"}, nil
	}
	return result, invokeErr
}

func (host conversationClaimBoundToolHost) ReconcileConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	bound, err := host.service.bindConversationToolEffectClaim(ctx, request)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	callCtx, cancel := host.service.externalCallContext(ctx, time.Duration(bound.Definition.TimeoutMillis)*time.Millisecond)
	defer cancel()
	progressCtx, tracker := host.progressContext(callCtx, bound)
	result, reconcileErr := host.service.conversationOptions().ToolHost.ReconcileConversationTool(progressCtx, bound)
	if callCtx.Err() != nil && ctx.Err() == nil {
		reconcileErr = errors.Join(reconcileErr, callCtx.Err())
	}
	if reconcileErr == nil && result.Status == "completed" && tracker != nil && !tracker.complete() {
		return agentsdk.ConversationToolResult{Status: "failed", ErrorCode: "tool_progress_incomplete"}, nil
	}
	return result, reconcileErr
}

type conversationToolEffectProgressTracker struct {
	mu       sync.Mutex
	plan     []toolsdk.ProgressStep
	statuses map[string]string
}

func newConversationToolEffectProgressTracker(plan []toolsdk.ProgressStep) *conversationToolEffectProgressTracker {
	return &conversationToolEffectProgressTracker{plan: append([]toolsdk.ProgressStep(nil), plan...), statuses: make(map[string]string, len(plan))}
}

func (tracker *conversationToolEffectProgressTracker) record(progress toolsdk.Progress) {
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	tracker.statuses[progress.Key] = progress.Status
	tracker.mu.Unlock()
}

func (tracker *conversationToolEffectProgressTracker) complete() bool {
	if tracker == nil {
		return true
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	for _, stage := range tracker.plan {
		status := tracker.statuses[stage.Key]
		if status != toolsdk.ProgressStatusCompleted && !(stage.Optional && status == toolsdk.ProgressStatusSkipped) {
			return false
		}
	}
	return true
}

func (host conversationClaimBoundToolHost) progressContext(ctx context.Context, request agentsdk.ConversationToolRequest) (context.Context, *conversationToolEffectProgressTracker) {
	if host.service == nil || len(request.Definition.ExecutionPlan) == 0 {
		return ctx, nil
	}
	claim, ok := conversationEffectClaim(ctx)
	if !ok {
		return ctx, nil
	}
	tracker := newConversationToolEffectProgressTracker(request.Definition.ExecutionPlan)
	progressCtx := toolsdk.WithProgressReporter(ctx, func(progressCtx context.Context, progress toolsdk.Progress) error {
		if err := host.service.appendConversationRunProgress(progressCtx, claim, "tool_progress", request.Call.Name, progress.Key, request.Call.ID, progress.Status, progress.Detail); err != nil {
			return fmt.Errorf("project Conversation Tool Effect progress: %w", err)
		}
		if err := host.service.conversationRepository().AppendEvent(progressCtx, claim, "tool.progress", map[string]any{
			"step": request.Step, "attempt": claim.Run.Attempt, "call_id": request.Call.ID, "tool": request.Call.Name,
			"progress_key": progress.Key, "detail": progress.Detail, "status": progress.Status, "updated_at": time.Now().UTC(),
		}); err != nil {
			return fmt.Errorf("persist Conversation Tool Effect progress: %w", err)
		}
		tracker.record(progress)
		return nil
	})
	return progressCtx, tracker
}

type conversationClaimBoundBatchToolHost struct {
	conversationClaimBoundToolHost
	invoker enterpriseconversation.ToolBatchInvoker
}

func (host conversationClaimBoundBatchToolHost) InvokeConversationTools(ctx context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	bound, err := host.service.bindConversationToolEffectClaims(ctx, requests)
	if err != nil {
		return nil, nil, err
	}
	if len(bound) == 0 {
		return nil, nil, conversationFailure("bad_request", "tool_batch_invalid")
	}
	callCtx, cancel := host.service.externalCallContext(ctx, time.Duration(bound[0].Definition.TimeoutMillis)*time.Millisecond)
	defer cancel()
	results, itemErrors, invokeErr := host.invoker.InvokeConversationTools(callCtx, bound)
	if callCtx.Err() != nil && ctx.Err() == nil {
		invokeErr = errors.Join(invokeErr, callCtx.Err())
	}
	return results, itemErrors, invokeErr
}

type conversationClaimBoundFullBatchToolHost struct {
	conversationClaimBoundBatchToolHost
	reconciler enterpriseconversation.ToolBatchReconciler
}

func (host conversationClaimBoundFullBatchToolHost) ReconcileConversationTools(ctx context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	bound, err := host.service.bindConversationToolEffectClaims(ctx, requests)
	if err != nil {
		return nil, nil, err
	}
	if len(bound) == 0 {
		return nil, nil, conversationFailure("bad_request", "tool_batch_invalid")
	}
	callCtx, cancel := host.service.externalCallContext(ctx, time.Duration(bound[0].Definition.TimeoutMillis)*time.Millisecond)
	defer cancel()
	results, itemErrors, reconcileErr := host.reconciler.ReconcileConversationTools(callCtx, bound)
	if callCtx.Err() != nil && ctx.Err() == nil {
		reconcileErr = errors.Join(reconcileErr, callCtx.Err())
	}
	return results, itemErrors, reconcileErr
}

func (s *conversationToolUseCases) conversationToolEffectHost() agentsdk.ConversationToolHost {
	base := conversationClaimBoundToolHost{service: s}
	invoker, batch := s.options.ToolHost.(enterpriseconversation.ToolBatchInvoker)
	if !batch {
		return base
	}
	batchHost := conversationClaimBoundBatchToolHost{conversationClaimBoundToolHost: base, invoker: invoker}
	reconciler, fullBatch := s.options.ToolHost.(enterpriseconversation.ToolBatchReconciler)
	if !fullBatch {
		return batchHost
	}
	return conversationClaimBoundFullBatchToolHost{conversationClaimBoundBatchToolHost: batchHost, reconciler: reconciler}
}

func newConversationToolRegistrationCatalog(protocols *conversationToolProtocolRegistry, definitions []agentsdk.ConversationToolDefinition) (*conversationToolRegistrationCatalog, error) {
	if protocols == nil {
		return nil, errors.Join(harnessports.ErrEffectRegistryInvalid, fmt.Errorf("Conversation Tool protocol registry is unavailable"))
	}
	frozen := make([]agentsdk.ConversationToolDefinition, len(definitions))
	for index, definition := range definitions {
		frozen[index] = cloneRegisteredConversationTool(definition)
	}
	if _, err := compileConversationTools(protocols, frozen); err != nil {
		return nil, errors.Join(harnessports.ErrEffectRegistryInvalid, fmt.Errorf("compile Conversation Tool registrations: %w", err))
	}
	sort.Slice(frozen, func(i, j int) bool { return frozen[i].Key < frozen[j].Key })
	byKey := make(map[string]agentsdk.ConversationToolDefinition, len(frozen))
	for _, definition := range frozen {
		byKey[definition.Key] = definition
	}
	return &conversationToolRegistrationCatalog{definitions: frozen, byKey: byKey, protocols: protocols}, nil
}

func cloneRegisteredConversationTool(definition agentsdk.ConversationToolDefinition) agentsdk.ConversationToolDefinition {
	definition.InputSchema = append([]byte(nil), definition.InputSchema...)
	definition.OutputSchema = append([]byte(nil), definition.OutputSchema...)
	definition.ExecutionPlan = append([]toolsdk.ProgressStep(nil), definition.ExecutionPlan...)
	return definition
}

func (catalog *conversationToolRegistrationCatalog) definitionsCopy() []agentsdk.ConversationToolDefinition {
	if catalog == nil {
		return nil
	}
	out := make([]agentsdk.ConversationToolDefinition, len(catalog.definitions))
	for index, definition := range catalog.definitions {
		out[index] = cloneRegisteredConversationTool(definition)
	}
	return out
}

func (catalog *conversationToolRegistrationCatalog) accepts(definition agentsdk.ConversationToolDefinition) bool {
	if catalog == nil {
		return false
	}
	registered, found := catalog.byKey[definition.Key]
	return found && sameRegisteredConversationToolDefinition(catalog.protocols, registered, definition)
}

// conversationRegisteredToolDefinition binds any startup placeholder to the
// exact generic contract used by the catalog compiler. Registration identity
// must not depend on an intentionally non-executable SDK placeholder, while a
// later task-scoped specialization remains a distinct frozen definition.
func conversationRegisteredToolDefinition(protocols *conversationToolProtocolRegistry, definition agentsdk.ConversationToolDefinition) (agentsdk.ConversationToolDefinition, error) {
	definition = cloneRegisteredConversationTool(definition)
	inputSchema, err := conversationToolInputContractSchema(protocols, definition)
	if err != nil {
		return agentsdk.ConversationToolDefinition{}, err
	}
	definition.InputSchema = append([]byte(nil), inputSchema...)
	return definition, nil
}

func conversationRegisteredToolDefinitionDigest(protocols *conversationToolProtocolRegistry, definition agentsdk.ConversationToolDefinition) string {
	normalized, err := conversationRegisteredToolDefinition(protocols, definition)
	if err != nil {
		return ""
	}
	digest, err := enterpriseconversation.ToolDefinitionDigest(normalized)
	if err != nil {
		return ""
	}
	return string(digest)
}

func sameRegisteredConversationToolDefinition(protocols *conversationToolProtocolRegistry, left, right agentsdk.ConversationToolDefinition) bool {
	leftDigest := conversationRegisteredToolDefinitionDigest(protocols, left)
	return leftDigest != "" && leftDigest == conversationRegisteredToolDefinitionDigest(protocols, right)
}

func conversationToolUsesDedicatedTerminalProtocol(protocols *conversationToolProtocolRegistry, definition agentsdk.ConversationToolDefinition) bool {
	return protocols.Dedicated(definition) && definition.Key == agentsdk.ConversationTaskCompletionSubmitTool().Key
}

func conversationToolUsesDedicatedExecutionProtocol(protocols *conversationToolProtocolRegistry, definition agentsdk.ConversationToolDefinition) bool {
	return protocols.Dedicated(definition) && !conversationToolUsesDedicatedTerminalProtocol(protocols, definition)
}

func conversationToolUsesDedicatedProtocol(protocols *conversationToolProtocolRegistry, definition agentsdk.ConversationToolDefinition) bool {
	return conversationToolUsesDedicatedTerminalProtocol(protocols, definition) || conversationToolUsesDedicatedExecutionProtocol(protocols, definition)
}

func (s *conversationToolUseCases) prepareConversationToolRegistrations(personal bool) error {
	if s == nil {
		return fmt.Errorf("prepare Conversation Tool registrations: service is nil")
	}
	definitions := append([]agentsdk.ConversationToolDefinition(nil), s.options.ToolDefinitions...)
	definitions = s.appendRuntimeConversationToolRegistrations(definitions)
	if personal {
		for _, definition := range append(agentPersonalConversationTools(), agentsdk.ArtifactConversationTools()...) {
			if definition.Key == agentsdk.ConversationCodeToolKey || agentsdk.IsConversationCodingTool(definition.Key) {
				continue
			}
			if _, collaboration := collaborationTool(definition.Key); collaboration {
				continue
			}
			definitions = append(definitions, definition)
		}
	}
	definitions = append(definitions, s.collaborationTools...)
	if len(s.options.Skills) > 0 {
		definitions = append(definitions, agentsdk.ConversationSkillLoadTool())
	}
	catalog, err := newConversationToolRegistrationCatalog(s.toolProtocols, definitions)
	if err != nil {
		return fmt.Errorf("prepare Conversation Tool registrations: %w", err)
	}
	s.registeredTools = catalog
	return nil
}

func (s *conversationToolUseCases) appendRuntimeConversationToolRegistrations(definitions []agentsdk.ConversationToolDefinition) []agentsdk.ConversationToolDefinition {
	if s == nil {
		return definitions
	}
	if s.options.CodeRuntime != nil {
		definitions = append(definitions, agentsdk.ConversationCodeTool())
	}
	if s.options.CodingRuntime != nil {
		definitions = append(definitions, agentsdk.ConversationCodingTools()...)
	}
	return definitions
}

// assembleConversationEffectRuntime is a startup compiler. Runtime never
// discovers or describes Handlers after workers begin, and concrete Tool keys
// remain registration data rather than branches in the generic Kernel.
func (s *conversationToolUseCases) assembleConversationEffectRuntime() error {
	if s == nil {
		return fmt.Errorf("assemble Conversation Effect Runtime: service is nil")
	}
	if s.registeredTools == nil {
		catalog, err := newConversationToolRegistrationCatalog(s.toolProtocols, s.appendRuntimeConversationToolRegistrations(append([]agentsdk.ConversationToolDefinition(nil), s.options.ToolDefinitions...)))
		if err != nil {
			return fmt.Errorf("assemble Conversation Effect Runtime registrations: %w", err)
		}
		s.registeredTools = catalog
	}
	registeredDefinitions := s.registeredTools.definitionsCopy()
	effectDefinitions := make([]agentsdk.ConversationToolDefinition, 0, len(registeredDefinitions))
	for _, definition := range registeredDefinitions {
		if definition.Key == agentsdk.ConversationCodeToolKey || agentsdk.IsConversationCodingTool(definition.Key) {
			continue
		}
		// completion_submit is compiled into a task-scoped terminal contract and
		// settled by the task terminal protocol. It is publication data, not a
		// generic external Effect Handler registration.
		if conversationToolUsesDedicatedProtocol(s.toolProtocols, definition) {
			continue
		}
		if handler, interaction, err := s.interactionRegistry.Resolve(definition); err != nil {
			return fmt.Errorf("assemble Conversation Interaction registration %q: %w", definition.Key, err)
		} else if interaction {
			_ = handler
			continue
		}
		effectDefinitions = append(effectDefinitions, definition)
	}
	toolHandlerCount := len(effectDefinitions)
	if s.options.CodingRuntime != nil {
		toolHandlerCount += len(agentsdk.ConversationCodingTools())
	}
	if s.options.CodeRuntime != nil {
		toolHandlerCount++
	}
	if s.models == nil && (s.model != nil || s.options.RunPlanningModel != nil || len(s.options.AgentModels) != 0) {
		return fmt.Errorf("assemble Conversation Effect Runtime: compiled Model registry is required")
	}
	modelKeys := s.models.modelKeys(true)
	sort.Strings(modelKeys)
	handlerCount := toolHandlerCount + len(modelKeys) + 2
	if handlerCount == 0 {
		return nil
	}
	if toolHandlerCount > 0 && s.options.ToolHost == nil {
		return fmt.Errorf("assemble Conversation Effect Runtime: Tool definitions require a Tool Host")
	}
	adapterRegistrations := make([]enterpriseconversation.ToolEffectAdapterRegistration, 0, 1)
	if s.options.CodeRuntime != nil {
		adapterRegistrations = append(adapterRegistrations, enterpriseconversation.ToolEffectAdapterRegistration{
			ToolKey: agentsdk.ConversationCodeToolKey,
			Adapter: enterpriseconversation.NewCodeToolEffectAdapter(),
		})
	}
	adapterRegistry, err := enterpriseconversation.NewToolEffectAdapterRegistry(enterpriseconversation.NewStandardToolEffectAdapter(), adapterRegistrations...)
	if err != nil {
		return fmt.Errorf("compile Conversation Tool Effect adapters: %w", err)
	}
	handlers := make([]harnessports.EffectHandler, 0, handlerCount)
	handlerDiagnostics := make([]error, 0)
	appendHandler := func(path string, handler harnessports.EffectHandler, handlerErr error) {
		if handlerErr != nil {
			handlerDiagnostics = append(handlerDiagnostics, fmt.Errorf("%s: %w", path, handlerErr))
			return
		}
		if handler == nil {
			handlerDiagnostics = append(handlerDiagnostics, fmt.Errorf("%s: Handler is nil", path))
			return
		}
		handlers = append(handlers, handler)
	}
	toolAuthorizer := s.conversationToolEffectAuthorizer()
	toolHost := s.conversationToolEffectHost()
	memoryHandler, err := enterpriseconversation.NewMemoryEffectHandler(conversationMemoryEffectHost{service: s})
	appendHandler("handlers.memory", memoryHandler, err)
	memorySnapshotHandler, err := enterpriseconversation.NewMemorySnapshotEffectHandler(conversationMemorySnapshotEffectHost{service: s})
	appendHandler("handlers.memory_snapshot", memorySnapshotHandler, err)
	modelHost := conversationModelEffectHost{
		service: s, preflight: s.modelEffectPreflight,
	}
	modelControls := make([]enterpriseconversation.ModelControlDescriptor, 0, len(modelKeys))
	for _, control := range s.models.controls() {
		if s.modelRouter != nil && !s.modelRouter.policy.Allows(control.Model.Key) {
			handlerDiagnostics = append(handlerDiagnostics, fmt.Errorf("models.%s: Model policy denies Handler publication", control.Model.Key))
			continue
		}
		modelControls = append(modelControls, control)
	}
	modelHandlers, modelHandlerErr := enterpriseconversation.NewModelEffectHandlers(modelControls, modelHost)
	if modelHandlerErr != nil {
		handlerDiagnostics = append(handlerDiagnostics, fmt.Errorf("models.handlers: %w", modelHandlerErr))
	} else {
		handlers = append(handlers, modelHandlers...)
	}
	toolHandlers, err := enterpriseconversation.NewToolEffectHandlers(effectDefinitions, toolAuthorizer, toolHost)
	if err != nil {
		handlerDiagnostics = append(handlerDiagnostics, fmt.Errorf("tools.handlers: %w", err))
	} else {
		handlers = append(handlers, toolHandlers...)
	}
	if s.options.CodingRuntime != nil {
		baseAuthorizer := conversationCodingAuthorizer{s: s}
		authorizer := conversationCodingEffectAuthorizer{service: s, base: baseAuthorizer}
		codingHandlers, codingErr := enterpriseconversation.NewCodingEffectHandlers(agentsdk.ConversationCodingTools(), authorizer, s.options.CodingRuntime)
		if codingErr != nil {
			handlerDiagnostics = append(handlerDiagnostics, fmt.Errorf("coding_tools.handlers: %w", codingErr))
		} else {
			handlers = append(handlers, codingHandlers...)
		}
	}
	if s.options.CodeRuntime != nil {
		host := conversationCodeEffectHost{service: s}
		handler, err := enterpriseconversation.NewCodeEffectHandler(host, host)
		appendHandler("tools.domainry_code.handler", handler, err)
	}
	if len(handlerDiagnostics) != 0 {
		return errors.Join(append([]error{harnessports.ErrEffectRegistryInvalid}, handlerDiagnostics...)...)
	}
	registry, err := harnessports.NewEffectRegistry(handlers...)
	if err != nil {
		return fmt.Errorf("compile Conversation Effect Registry: %w", err)
	}
	workers := s.options.Workers
	if workers <= 0 {
		workers = 2
	}
	parallelTools := s.options.MaxParallelTools
	if parallelTools <= 0 {
		parallelTools = 4
	}
	dispatcher, err := execution.NewEffectDispatcherWithResourceLimits(registry, execution.EffectResourceLimits{
		Model:       max(2, workers),
		ReadTool:    parallelTools,
		WriteTool:   max(1, min(parallelTools, workers/2)),
		Code:        max(1, min(2, workers)),
		Interaction: workers,
	})
	if err != nil {
		return fmt.Errorf("assemble Conversation Effect Dispatcher: %w", err)
	}
	// Provider/Tool call deadlines belong to their immutable Handler boundary.
	// Kernel settlement is a separate durable operation and must not inherit a
	// short external-call timeout, otherwise a timed-out write cannot persist its
	// uncertain receipt or reconciliation wait.
	settlementTimeout := 5 * time.Second
	if s.options.RunTimeout > 0 {
		settlementTimeout = min(settlementTimeout, s.options.RunTimeout)
	}
	runtime, err := execution.NewEffectRuntime(dispatcher, settlementTimeout)
	if err != nil {
		return fmt.Errorf("assemble Conversation Effect Runtime: %w", err)
	}
	s.effectRegistry, s.effectDispatcher, s.effectRuntime, s.toolEffectAdapters = registry, dispatcher, runtime, adapterRegistry
	s.handlerDigest = runtime.SpecDigest()
	return nil
}
