package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/observability"
	"github.com/domainry/domainry-foundation/logging"
)

// conversationRunAdmission owns the invariant that a claimed Run reaches
// model execution with one frozen, currently authorized and budget-valid input.
// It does not execute a model or commit a terminal result.
type conversationRunAdmission struct {
	lifecycle       conversationRunAdmissionLifecycle
	agents          conversationRunAdmissionAgents
	models          conversationRunAdmissionModels
	sessions        conversationRunAdmissionSessions
	authority       conversationRunAdmissionAuthority
	plans           conversationRunAdmissionPlans
	sourceContext   conversationRunAdmissionSourceContext
	sourceAuthority conversationRunAdmissionSourceAuthority
	contexts        conversationRunAdmissionContexts
	repository      conversationRunAdmissionRepository
	limits          conversationRunAdmissionLimits
	control         *conversationRunControl

	toolExecutionEnabled bool
	planningEnabled      bool
}

type conversationRunAdmissionLifecycle interface {
	selectConversationLifecycle(*agentsdk.ConversationLifecycleManifest) error
	applyConversationContextLimitLifecycle(context.Context, persistence.ConversationClaim) (context.Context, error)
	applyConversationContextLifecycle(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelRequest, error)
}

type conversationRunAdmissionAgents interface {
	selectConversationAgent(context.Context, *agentsdk.ConversationAgentSnapshot, agentsdk.ConversationAuthority) (context.Context, error)
}

type conversationRunAdmissionModels interface {
	selectConversationTaskModel(context.Context, *agentsdk.ConversationModelSelection) (context.Context, error)
	resumePendingConversationModelRetry(context.Context) error
	currentConversationModelDescriptor(context.Context) (agentsdk.ConversationModelDescriptor, error)
	conversationContextLimit(context.Context) int
}

type conversationRunAdmissionSessions interface {
	openConversationRunSession(context.Context, persistence.ConversationClaim) (*execution.RunSession, error)
}

type conversationRunAdmissionAuthority interface {
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
}

type conversationRunAdmissionPlans interface {
	appendConversationRunProgress(context.Context, persistence.ConversationClaim, string, string, string, string, string, string) error
	ensureConversationRunPlan(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) (persistence.ConversationClaim, error)
}

type conversationRunAdmissionSourceContext interface {
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
}

type conversationRunAdmissionSourceAuthority interface {
	authorizeConversationModelInput(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) error
}

type conversationRunAdmissionContexts interface {
	buildConversationContext(context.Context, persistence.ConversationClaim) (agentsdk.ConversationModelRequest, error)
}

type conversationRunAdmissionRepository interface {
	ModelInput(context.Context, persistence.ConversationClaim, *agentsdk.ConversationModelRequest) (agentsdk.ConversationModelRequest, bool, error)
}

type conversationRunAdmissionLimits interface {
	conversationRunLimits(persistence.ConversationClaim) (int, int, int, time.Duration)
}

type conversationRunAdmissionDependencies struct {
	lifecycle       conversationRunAdmissionLifecycle
	agents          conversationRunAdmissionAgents
	models          conversationRunAdmissionModels
	sessions        conversationRunAdmissionSessions
	authority       conversationRunAdmissionAuthority
	plans           conversationRunAdmissionPlans
	sourceContext   conversationRunAdmissionSourceContext
	sourceAuthority conversationRunAdmissionSourceAuthority
	contexts        conversationRunAdmissionContexts
	repository      conversationRunAdmissionRepository
	limits          conversationRunAdmissionLimits
	control         *conversationRunControl

	toolExecutionEnabled bool
	planningEnabled      bool
}

func newConversationRunAdmission(dependencies conversationRunAdmissionDependencies) (*conversationRunAdmission, error) {
	if dependencies.lifecycle == nil || dependencies.agents == nil || dependencies.models == nil || dependencies.sessions == nil || dependencies.authority == nil || dependencies.plans == nil || dependencies.sourceContext == nil || dependencies.sourceAuthority == nil || dependencies.contexts == nil || dependencies.repository == nil || dependencies.limits == nil || dependencies.control == nil {
		return nil, fmt.Errorf("Conversation Run admission dependencies are incomplete")
	}
	return &conversationRunAdmission{
		lifecycle: dependencies.lifecycle, agents: dependencies.agents, models: dependencies.models,
		sessions: dependencies.sessions, authority: dependencies.authority, plans: dependencies.plans,
		sourceContext: dependencies.sourceContext, sourceAuthority: dependencies.sourceAuthority,
		contexts: dependencies.contexts, repository: dependencies.repository,
		limits: dependencies.limits, control: dependencies.control,
		toolExecutionEnabled: dependencies.toolExecutionEnabled, planningEnabled: dependencies.planningEnabled,
	}, nil
}

type conversationRunAdmissionResult struct {
	ctx            context.Context
	claim          persistence.ConversationClaim
	session        *execution.RunSession
	input          agentsdk.ConversationModelRequest
	maxOutputBytes int
	cause          error
}

func (admission *conversationRunAdmission) Admit(parent context.Context, claim persistence.ConversationClaim) (conversationRunAdmissionResult, error) {
	if admission == nil {
		return conversationRunAdmissionResult{}, fmt.Errorf("Conversation Run admission is unavailable")
	}
	result := conversationRunAdmissionResult{ctx: parent, claim: claim}
	selectionErr := admission.lifecycle.selectConversationLifecycle(claim.Run.Lifecycle)
	if selectionErr == nil {
		result.ctx, selectionErr = admission.agents.selectConversationAgent(result.ctx, claim.Run.Agent, claim.Authority)
	}
	if selectionErr == nil && claim.Run.BackgroundTask != nil {
		result.ctx, selectionErr = admission.models.selectConversationTaskModel(result.ctx, claim.Run.BackgroundTask.Model)
	}
	_, _, result.maxOutputBytes, _ = admission.limits.conversationRunLimits(claim)

	var err error
	result.session, err = admission.sessions.openConversationRunSession(result.ctx, claim)
	if err == nil {
		result.ctx = withConversationRunSession(result.ctx, result.session)
		admission.control.BindSession(claim.Run.ID, claim.Fence, result.session)
	}
	recoveringModelEffect := false
	if err == nil {
		recoveringModelEffect, err = recoveringConversationModelEffectForRun(result.session, claim.Run.Attempt)
	}
	if err == nil && !recoveringModelEffect {
		err = admission.authority.authorizeConversationClaim(result.ctx, claim, "execute")
	}
	if err == nil {
		err = admission.models.resumePendingConversationModelRetry(result.ctx)
		var deferred *conversationRunRetryDeferred
		if errors.As(err, &deferred) {
			return result, err
		}
	}
	if selectionErr != nil {
		err = selectionErr
	}
	if err == nil && claim.Run.Plan != nil && len(claim.Run.Plan.Steps) > 0 && claim.Run.Plan.Steps[0].Binding.Kind == "model" {
		err = admission.plans.appendConversationRunProgress(result.ctx, claim, "model", "", "", "", agentsdk.ConversationRunProgressStarted, "")
	}
	if err == nil && !recoveringModelEffect {
		result.ctx, err = admission.sourceContext.delegationRunSourceContext(result.ctx, claim.Run, claim.Authority)
	}
	var found bool
	if err == nil {
		result.input, found, err = admission.repository.ModelInput(result.ctx, claim, nil)
	}
	if err == nil && !found {
		result.ctx, err = admission.lifecycle.applyConversationContextLimitLifecycle(result.ctx, claim)
		if err == nil {
			result.input, err = admission.contexts.buildConversationContext(result.ctx, claim)
		}
		if err == nil {
			result.input, err = admission.lifecycle.applyConversationContextLifecycle(result.ctx, claim, result.input)
		}
		if err == nil {
			result.input, _, err = admission.repository.ModelInput(result.ctx, claim, &result.input)
		}
	}
	if err == nil {
		descriptor, descriptorErr := admission.models.currentConversationModelDescriptor(result.ctx)
		if descriptorErr != nil {
			err = descriptorErr
		} else if result.input.ModelIdentity != descriptor.Identity || mustConversationDigest(result.input.ModelCapabilities) != mustConversationDigest(descriptor.Capabilities) || result.input.ReasoningEffort != descriptor.DefaultReasoningEffort {
			err = conversationFailure("conflict", "model_changed")
		}
	}
	if err == nil && !recoveringModelEffect {
		err = admission.sourceAuthority.authorizeConversationModelInput(result.ctx, claim, result.input)
	}
	if err == nil {
		contextBytes, sizeErr := conversationContextSize(result.input.Messages)
		if sizeErr != nil {
			err = sizeErr
		} else if contextBytes > admission.models.conversationContextLimit(result.ctx) {
			err = fmt.Errorf("frozen context exceeds current configured budget")
		}
	}
	if err == nil && admission.toolExecutionEnabled && admission.planningEnabled {
		result.claim, err = admission.plans.ensureConversationRunPlan(result.ctx, claim, result.input)
	}
	if err == nil {
		// Effect authorization and invocation share this exact claimed product
		// projection with the already-open Run Session. The Effect host validates
		// identity, attempt and fence before reusing it.
		result.ctx = withConversationRunClaim(result.ctx, result.claim)
	}
	result.cause = err
	return result, nil
}

// conversationRunEffectSettlement owns the invariant that one admitted model
// input yields exactly one control outcome: retry, wait, or a validated result
// plus all synchronous post-model Effect outcomes required before delivery.
type conversationRunEffectSettlement struct {
	execution conversationRunEffectExecution
	authority conversationRunEffectAuthority
	memory    conversationRunMemoryEffects

	toolExecutionEnabled bool
}

type conversationRunEffectExecution interface {
	generateConversationExecution(context.Context, *execution.RunSession, persistence.ConversationClaim, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error)
	generateConversationReply(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error)
}

type conversationRunEffectAuthority interface {
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
}

type conversationRunMemoryEffects interface {
	updateConversationMemory(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest, *agentsdk.ConversationModelResult) error
	runConversationMemoryEffect(context.Context, persistence.ConversationClaim, []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidate, []agentsdk.AgentMemoryCandidateReceipt, error)
}

func newConversationRunEffectSettlement(executionPort conversationRunEffectExecution, authority conversationRunEffectAuthority, memory conversationRunMemoryEffects, toolExecutionEnabled bool) (*conversationRunEffectSettlement, error) {
	if executionPort == nil || authority == nil || memory == nil {
		return nil, fmt.Errorf("Conversation Run Effect settlement dependencies are incomplete")
	}
	return &conversationRunEffectSettlement{execution: executionPort, authority: authority, memory: memory, toolExecutionEnabled: toolExecutionEnabled}, nil
}

type conversationRunEffectDiagnostics struct {
	executionFailure    error
	memoryUpdateFailure error
	memoryEffectFailure error
}

type conversationRunEffectResult struct {
	result      agentsdk.ConversationModelResult
	code        string
	cause       error
	memoryErr   error
	waiting     bool
	diagnostics conversationRunEffectDiagnostics
}

func (settlement *conversationRunEffectSettlement) Settle(admitted conversationRunAdmissionResult) (conversationRunEffectResult, error) {
	if settlement == nil {
		return conversationRunEffectResult{}, fmt.Errorf("Conversation Run Effect settlement is unavailable")
	}
	out := conversationRunEffectResult{}
	terminalProtocol, terminalCause := compileConversationModelTerminalProtocol(admitted.input, admitted.claim.Run)
	if terminalCause != nil {
		out.code = "interactive_output_schema_invalid"
	}
	var generationErr error
	if out.code == "" {
		if settlement.toolExecutionEnabled {
			out.result, generationErr = settlement.execution.generateConversationExecution(admitted.ctx, admitted.session, admitted.claim, admitted.input)
		} else {
			out.result, generationErr = settlement.execution.generateConversationReply(admitted.ctx, admitted.claim, admitted.input)
		}
		var deferred *conversationRunRetryDeferred
		if errors.As(generationErr, &deferred) {
			return out, generationErr
		}
		if errors.Is(generationErr, errConversationWaiting) {
			out.waiting = true
			return out, nil
		}
		if generationErr != nil {
			out.diagnostics.executionFailure = generationErr
			out.code = conversationModelFailureCode(generationErr, "provider_failed")
		} else if !conversationText(out.result.Content, admitted.maxOutputBytes, true) {
			out.code = "response_invalid"
		} else if _, terminalCause = terminalProtocol.Validate(out.result); terminalCause != nil {
			out.code = "response_invalid"
		}
		if _, encodeErr := json.Marshal(out.result); encodeErr != nil {
			out.code = "response_invalid"
			terminalCause = errors.Join(terminalCause, fmt.Errorf("encode Conversation Model result: %w", encodeErr))
		}
	}
	if out.code == "" {
		if err := settlement.authority.authorizeConversationClaim(admitted.ctx, admitted.claim, "commit"); err != nil {
			out.code = conversationModelFailureCode(err, "execution_authorization_unavailable")
			terminalCause = errors.Join(terminalCause, err)
		}
	}
	if out.code == "" {
		if err := settlement.memory.updateConversationMemory(admitted.ctx, admitted.claim, admitted.input, &out.result); err != nil {
			out.diagnostics.memoryUpdateFailure = err
		}
	}
	if out.code == "" && out.result.Memory != nil && len(out.result.Memory.Candidates) != 0 {
		candidates, receipts, err := settlement.memory.runConversationMemoryEffect(admitted.ctx, admitted.claim, out.result.Memory.Candidates)
		if len(candidates) != 0 {
			out.result.Memory.Candidates = candidates
		}
		if len(receipts) != 0 {
			out.result.Memory.CandidateReceipts = receipts
		}
		if err != nil {
			out.memoryErr = fmt.Errorf("deliver Conversation memory candidates: %w", err)
			out.diagnostics.memoryEffectFailure = out.memoryErr
		}
	}
	if admitted.ctx.Err() != nil {
		out.code = conversationCancellationCode(admitted.ctx)
		terminalCause = errors.Join(terminalCause, context.Cause(admitted.ctx))
	}
	out.cause = errors.Join(generationErr, terminalCause)
	return out, nil
}

// conversationRunDeliveryCoordinator owns the terminal publication invariant:
// plan finalization and the Kernel/product projection commit happen before
// local wakeups and lifecycle delivery are emitted.
type conversationRunDeliveryCoordinator struct {
	terminal  conversationRunTerminalCommitter
	coding    conversationRunCodingScope
	signals   conversationRunDeliverySignals
	lifecycle conversationRunTerminalLifecycle
}

type conversationRunTerminalCommitter interface {
	finalizeConversationRunPlan(context.Context, persistence.ConversationClaim, string) (string, error)
	commitConversationTerminal(context.Context, *execution.RunSession, persistence.ConversationClaim, agentsdk.ConversationModelResult, string, error) error
}

type conversationRunCodingScope interface {
	closeConversationCodingScope(context.Context, agentsdk.ConversationAuthority, string, string) error
}

type conversationRunDeliverySignals interface {
	signalConversationTasks()
	signalConversationFollowUps()
}

type conversationRunTerminalLifecycle interface {
	dispatchConversationTerminalLifecycle(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority)
}

func newConversationRunDeliveryCoordinator(terminal conversationRunTerminalCommitter, coding conversationRunCodingScope, signals conversationRunDeliverySignals, lifecycle conversationRunTerminalLifecycle) (*conversationRunDeliveryCoordinator, error) {
	if terminal == nil || coding == nil || signals == nil || lifecycle == nil {
		return nil, fmt.Errorf("Conversation Run delivery dependencies are incomplete")
	}
	return &conversationRunDeliveryCoordinator{terminal: terminal, coding: coding, signals: signals, lifecycle: lifecycle}, nil
}

type conversationRunDeliveryResult struct {
	code    string
	outcome string
}

func (coordinator *conversationRunDeliveryCoordinator) CloseCodingScope(ctx context.Context, claim persistence.ConversationClaim) error {
	if coordinator == nil {
		return fmt.Errorf("Conversation Run delivery is unavailable")
	}
	return coordinator.coding.closeConversationCodingScope(ctx, claim.Authority, claim.Run.ConversationID, claim.Run.ID)
}

func (coordinator *conversationRunDeliveryCoordinator) Complete(parent context.Context, admitted conversationRunAdmissionResult, effects conversationRunEffectResult) (conversationRunDeliveryResult, error) {
	if coordinator == nil {
		return conversationRunDeliveryResult{}, fmt.Errorf("Conversation Run delivery is unavailable")
	}
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer finishCancel()

	code, cause := effects.code, errors.Join(admitted.cause, effects.cause)
	finalizedCode, finalizeErr := coordinator.terminal.finalizeConversationRunPlan(finishCtx, admitted.claim, code)
	if finalizeErr != nil {
		code = conversationModelFailureCode(finalizeErr, "run_plan_finalize_failed")
		cause = errors.Join(cause, fmt.Errorf("finalize Conversation Run plan: %w", finalizeErr))
	} else {
		code = finalizedCode
	}
	result := effects.result
	out := conversationRunDeliveryResult{code: code}
	if code != "" {
		out.outcome = "failed"
		result = agentsdk.ConversationModelResult{}
	}
	if err := coordinator.terminal.commitConversationTerminal(finishCtx, admitted.session, admitted.claim, result, code, cause); err != nil {
		return out, errors.Join(cause, effects.memoryErr, fmt.Errorf("commit Conversation Run terminal state: %w", err))
	}
	closeErr := coordinator.CloseCodingScope(finishCtx, admitted.claim)
	coordinator.signals.signalConversationTasks()
	coordinator.signals.signalConversationFollowUps()
	finished := admitted.claim.Run
	finished.Status, finished.ErrorCode, finished.Model, finished.Usage = "completed", code, result.Model, result.Usage
	finished.Memory = result.Memory
	if code != "" {
		finished.Status = "failed"
	}
	coordinator.lifecycle.dispatchConversationTerminalLifecycle(finishCtx, finished, admitted.claim.Authority)
	return out, errors.Join(cause, effects.memoryErr, closeErr)
}

// conversationRunOrchestrator owns one claimed Run from process-local
// registration through a terminal commit or an explicit retry/wait outcome.
// Its dependencies are cohesive objects; it never reaches through the facade.
type conversationRunOrchestrator struct {
	admission *conversationRunAdmission
	effects   *conversationRunEffectSettlement
	delivery  *conversationRunDeliveryCoordinator
	control   *conversationRunControl
}

func newConversationRunOrchestrator(admission *conversationRunAdmission, effects *conversationRunEffectSettlement, delivery *conversationRunDeliveryCoordinator, control *conversationRunControl) (*conversationRunOrchestrator, error) {
	if admission == nil || effects == nil || delivery == nil || control == nil {
		return nil, fmt.Errorf("Conversation Run orchestrator dependencies are incomplete")
	}
	return &conversationRunOrchestrator{admission: admission, effects: effects, delivery: delivery, control: control}, nil
}

func (orchestrator *conversationRunOrchestrator) Execute(parent context.Context, claim persistence.ConversationClaim, cancel context.CancelCauseFunc) (returnErr error) {
	if orchestrator == nil {
		return fmt.Errorf("Conversation Run orchestrator is unavailable")
	}
	defer orchestrator.control.Signal(claim.Run.ID)
	parent = observability.WithThread(parent, claim.Run.ConversationID)
	tracedParent, runSpan, traceErr := observability.StartAgentConsumer(parent, "agent.conversation.run", claim.Run.ID, claim.Run.Attempt, claim.TraceContext, claim.EligibleAt)
	if traceErr != nil {
		return fmt.Errorf("start durable Conversation Run trace: %w", traceErr)
	}
	parent = tracedParent
	traceOutcome, traceCode := "", ""
	defer func() {
		spanErr := returnErr
		var deferred *conversationRunRetryDeferred
		if errors.As(returnErr, &deferred) {
			traceOutcome, traceCode, spanErr = "retry_scheduled", "", nil
		}
		if traceCode == "" && spanErr != nil {
			traceCode = conversationModelFailureCode(spanErr, "execution_failed")
		}
		observability.Finish(runSpan, traceOutcome, traceCode, spanErr)
	}()

	orchestrator.control.Register(claim, cancel)
	defer orchestrator.control.Unregister(claim.Run.ID, claim.Fence)
	admitted, err := orchestrator.admission.Admit(parent, claim)
	if err != nil {
		var deferred *conversationRunRetryDeferred
		if errors.As(err, &deferred) {
			traceOutcome = "retry_scheduled"
		}
		return err
	}
	effects := conversationRunEffectResult{}
	if admitted.cause != nil {
		effects.code = conversationModelFailureCode(admitted.cause, "context_failed")
	} else {
		effects, err = orchestrator.effects.Settle(admitted)
		if err != nil {
			var deferred *conversationRunRetryDeferred
			if errors.As(err, &deferred) {
				traceOutcome = "retry_scheduled"
			}
			return err
		}
		if effects.waiting {
			traceOutcome = "waiting"
			return nil
		}
	}
	orchestrator.recordEffectDiagnostics(admitted.ctx, effects.diagnostics)

	if parent.Err() != nil {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		closeErr := orchestrator.delivery.CloseCodingScope(closeCtx, admitted.claim)
		closeCancel()
		if closeErr != nil {
			logging.RecordFailure(admitted.ctx, "agent_coding_scope_close_failed", closeErr, logging.Failure{Stage: "coding_scope_close", Dependency: "coding_runtime"})
		}
		cause := context.Cause(parent)
		if cause == nil {
			cause = parent.Err()
		}
		return errors.Join(cause, closeErr)
	}
	delivered, err := orchestrator.delivery.Complete(parent, admitted, effects)
	traceOutcome, traceCode = delivered.outcome, delivered.code
	return err
}

func (*conversationRunOrchestrator) recordEffectDiagnostics(ctx context.Context, diagnostics conversationRunEffectDiagnostics) {
	if diagnostics.executionFailure != nil {
		logging.RecordFailure(ctx, "conversation_execution_failed", diagnostics.executionFailure, logging.Failure{Stage: "conversation_execution", Dependency: "agent_runtime"})
	}
	if diagnostics.memoryUpdateFailure != nil {
		logging.RecordFailure(ctx, "conversation_memory_candidate_update_failed", diagnostics.memoryUpdateFailure, logging.Failure{Stage: "memory_candidate_update", Dependency: "conversation_memory"})
	}
	if diagnostics.memoryEffectFailure != nil {
		logging.RecordFailure(ctx, "conversation_memory_candidate_delivery_failed", diagnostics.memoryEffectFailure, logging.Failure{Stage: "memory_candidate_delivery", Dependency: "memory_candidate_sink"})
	}
}
