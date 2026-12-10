package application

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type conversationRunSessionContextKey struct{}
type conversationRunClaimContextKey struct{}

type conversationModelEffectHost struct {
	service   conversationModelEffectHostDependencies
	preflight conversationModelEffectPreflight
}

type conversationModelEffectHostDependencies interface {
	conversationModelInvocationDependencies
	admitConversationModelInvocation(context.Context, agentpersistence.ConversationClaim, enterpriseconversation.ModelEffectRequest) (conversationModelInvocation, error)
	authorizeConversationModelInput(context.Context, agentpersistence.ConversationClaim, agentsdk.ConversationModelRequest) error
	conversationModelPolicyVersion(enterpriseconversation.ModelControlDescriptor) string
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	modelEffectClaim(context.Context, enterpriseconversation.ModelEffectScope) (agentpersistence.ConversationClaim, error)
	modelForEffectControl(enterpriseconversation.ModelControlDescriptor) (agentsdk.ConversationModel, error)
	reauthorizeExecutionInputs(context.Context, agentpersistence.ConversationClaim, agentpersistence.ConversationExecutionStep) error
	resolveConversationClaimAuthorization(context.Context, agentpersistence.ConversationClaim, string) (agentsdk.ConversationExecutionAuthorization, error)
}

type conversationModelInvocationDependencies interface {
	conversationModelAdmissions() *conversationModelAdmissionController
	generateConversationReplyAttemptWithModel(context.Context, agentpersistence.ConversationClaim, agentsdk.ConversationModelRequest, agentsdk.ConversationModel) (agentsdk.ConversationModelResult, error)
	invokeAdmittedConversationExecutionStep(context.Context, admittedConversationExecutionStep) (agentsdk.ConversationStepResult, error)
}

// conversationModelEffectPreflight is the minimum prepare-time authorization
// port injected by composition. The Tool role receives neither the Context nor
// Execution peer Use Case; it can only run the two read-only validation paths.
type conversationModelEffectPreflight struct {
	modelInput     func(context.Context, agentpersistence.ConversationClaim, agentsdk.ConversationModelRequest) error
	executionInput func(context.Context, agentpersistence.ConversationClaim, agentpersistence.ConversationExecutionStep) error
}

type conversationModelInvocation struct {
	control       enterpriseconversation.ModelControlDescriptor
	mode          string
	claim         agentpersistence.ConversationClaim
	model         agentsdk.ConversationModel
	request       *agentsdk.ConversationModelRequest
	step          *admittedConversationExecutionStep
	memory        *enterpriseconversation.ModelMemorySelection
	providerCache enterpriseconversation.ModelProviderCacheScope
	invocation    enterpriseconversation.ModelInvocationBoundary
}

type conversationModelEffectCommand struct {
	claim      agentpersistence.ConversationClaim
	attempt    agentsdk.ConversationModelAttempt
	descriptor agentsdk.ConversationModelDescriptor
	mode       string
	request    *agentsdk.ConversationModelRequest
	step       *agentsdk.ConversationStepRequest
	memory     *agentsdk.MemoryContextSnapshot
	workBudget *enterpriseconversation.ModelWorkBudgetReservation
	invocation enterpriseconversation.ModelInvocationBoundary
}

type recoveredConversationModelFailure struct {
	details agentsdk.ConversationModelFailureDetails
	cause   error
	effect  harness.EffectID
	attempt agentsdk.ConversationModelAttempt
}

func (failure *recoveredConversationModelFailure) Error() string {
	return "Conversation Model Effect failed: " + failure.details.ErrorCode
}

func (failure *recoveredConversationModelFailure) Unwrap() error { return failure.cause }

func (failure *recoveredConversationModelFailure) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	details := failure.details
	if len(details.Usage) != 0 {
		details.Usage = maps.Clone(details.Usage)
	}
	return details
}

// settledAttempt proves that this provider failure came from a successfully
// committed Effect settlement. Retry policy consumes this evidence instead of
// guessing from an arbitrary provider error or rereading a mutable session.
func (failure *recoveredConversationModelFailure) settledAttempt(attempt agentsdk.ConversationModelAttempt) bool {
	return failure != nil && failure.effect != "" && failure.attempt.RunAttempt == attempt.RunAttempt &&
		failure.attempt.Step == attempt.Step && failure.attempt.Number == attempt.Number
}

func withConversationRunSession(ctx context.Context, session *execution.RunSession) context.Context {
	return context.WithValue(ctx, conversationRunSessionContextKey{}, session)
}

func conversationRunSession(ctx context.Context) *execution.RunSession {
	session, _ := ctx.Value(conversationRunSessionContextKey{}).(*execution.RunSession)
	return session
}

func withConversationRunClaim(ctx context.Context, claim agentpersistence.ConversationClaim) context.Context {
	return context.WithValue(ctx, conversationRunClaimContextKey{}, claim)
}

func conversationRunClaim(ctx context.Context) (agentpersistence.ConversationClaim, bool) {
	claim, ok := ctx.Value(conversationRunClaimContextKey{}).(agentpersistence.ConversationClaim)
	return claim, ok
}

func recoveringConversationModelEffect(ctx context.Context, claim agentpersistence.ConversationClaim, step int) (bool, error) {
	session := conversationRunSession(ctx)
	if session == nil {
		return false, nil
	}
	return recoveringConversationModelEffectFromState(session.State(), claim.Run.Attempt, &step)
}

func recoveringConversationModelEffectForRun(session *execution.RunSession, runAttempt int) (bool, error) {
	if session == nil {
		return false, nil
	}
	return recoveringConversationModelEffectFromState(session.State(), runAttempt, nil)
}

func recoveringConversationModelEffectFromState(state harness.State, runAttempt int, step *int) (bool, error) {
	if runAttempt < 1 {
		return false, fmt.Errorf("Conversation Model Effect recovery Run attempt is invalid")
	}
	current, superseded := 0, 0
	for _, effect := range state.Effects() {
		if effect.Kind() != harness.EffectKindModel {
			continue
		}
		operation := effect.Request().Operation
		if operation == nil || operation.Scope() != "conversation.model" {
			return false, fmt.Errorf("Conversation Model Effect %q recovery coordinate is invalid", effect.ID())
		}
		if step != nil && int(operation.Step()) != *step {
			continue
		}
		if int(operation.RunAttempt()) == runAttempt && (effect.State() == harness.EffectStatePrepared || effect.State() == harness.EffectStateExecuting || effect.State() == harness.EffectStateUncertain) {
			current++
			continue
		}
		failure := effect.Failure()
		if int(operation.RunAttempt()) == runAttempt-1 && effect.State() == harness.EffectStateCancelled && failure != nil && failure.Code() == "model_attempt_superseded" {
			superseded++
		}
	}
	if current > 1 || current == 0 && superseded > 1 {
		return false, fmt.Errorf("Conversation Model Effect recovery coordinate is ambiguous")
	}
	return current == 1 || superseded == 1, nil
}

func (host conversationModelEffectHost) AuthorizeConversationModelEffect(ctx context.Context, request enterpriseconversation.ModelEffectRequest) (enterpriseconversation.ModelEffectAuthorization, error) {
	return host.authorizeConversationModelEffect(ctx, request, false)
}

func (host conversationModelEffectHost) ReauthorizeConversationModelEffect(ctx context.Context, request enterpriseconversation.ModelEffectRequest) (enterpriseconversation.ModelEffectAuthorization, error) {
	return host.authorizeConversationModelEffect(ctx, request, true)
}

func (host conversationModelEffectHost) authorizeConversationModelEffect(ctx context.Context, request enterpriseconversation.ModelEffectRequest, persistAdmission bool) (enterpriseconversation.ModelEffectAuthorization, error) {
	service := host.service
	if service == nil || host.preflight.modelInput == nil || host.preflight.executionInput == nil {
		return enterpriseconversation.ModelEffectAuthorization{}, fmt.Errorf("authorize Conversation Model Effect: service is nil")
	}
	claim, err := service.modelEffectClaim(ctx, request.Scope)
	if err != nil {
		return enterpriseconversation.ModelEffectAuthorization{}, err
	}
	stage := "model"
	if request.Mode == enterpriseconversation.ModelEffectModeSummary {
		stage = "summary"
		if request.Request != nil && request.Request.Purpose == "memory" {
			stage = "memory"
		}
	}
	authorization, err := service.resolveConversationClaimAuthorization(ctx, claim, stage)
	if err != nil {
		return enterpriseconversation.ModelEffectAuthorization{}, err
	}
	ctx, err = service.delegationRunSourceContext(ctx, claim.Run, claim.Authority)
	if err != nil {
		return enterpriseconversation.ModelEffectAuthorization{}, err
	}
	model, err := service.modelForEffectControl(request.Control)
	if err != nil || model == nil {
		return enterpriseconversation.ModelEffectAuthorization{}, errors.Join(conversationFailure("conflict", "model_changed"), err)
	}
	if request.Routing.PolicyVersion != service.conversationModelPolicyVersion(request.Control) {
		return enterpriseconversation.ModelEffectAuthorization{}, conversationFailure("conflict", "model_changed")
	}
	if request.Mode == enterpriseconversation.ModelEffectModeExecution {
		step := agentpersistence.ConversationExecutionStep{Number: request.Scope.Step, Input: *request.Step}
		if persistAdmission {
			err = service.reauthorizeExecutionInputs(ctx, claim, step)
		} else {
			err = host.preflight.executionInput(ctx, claim, step)
		}
		if err != nil {
			return enterpriseconversation.ModelEffectAuthorization{}, err
		}
	} else {
		if persistAdmission {
			err = service.authorizeConversationModelInput(ctx, claim, *request.Request)
		} else {
			err = host.preflight.modelInput(ctx, claim, *request.Request)
		}
		if err != nil {
			return enterpriseconversation.ModelEffectAuthorization{}, err
		}
	}
	return enterpriseconversation.ModelEffectAuthorization{Revision: authorization.Revision}, nil
}

func (host conversationModelEffectHost) InvokeConversationModelEffect(ctx context.Context, request enterpriseconversation.ModelEffectRequest) (enterpriseconversation.ModelEffectResult, error) {
	service := host.service
	if service == nil {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("invoke Conversation Model Effect: service is nil")
	}
	claim, err := service.modelEffectClaim(ctx, request.Scope)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, err
	}
	ctx, err = service.delegationRunSourceContext(ctx, claim.Run, claim.Authority)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, err
	}
	invocation, err := service.admitConversationModelInvocation(ctx, claim, request)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, err
	}
	return invocation.invoke(ctx, service)
}

func (s *conversationModelUseCases) admitConversationModelInvocation(ctx context.Context, claim agentpersistence.ConversationClaim, request enterpriseconversation.ModelEffectRequest) (conversationModelInvocation, error) {
	if s == nil {
		return conversationModelInvocation{}, fmt.Errorf("admit Conversation Model invocation: service is nil")
	}
	if claim.Run.ID != request.Scope.RunID || claim.Run.ConversationID != request.Scope.ConversationID || claim.Run.Attempt != request.Scope.RunAttempt || claim.Authority != request.Scope.Authority {
		return conversationModelInvocation{}, enterpriseconversation.ErrModelEffectInvalid
	}
	model, err := s.modelForEffectControl(request.Control)
	if err != nil {
		return conversationModelInvocation{}, err
	}
	if request.ProviderCache == nil || !request.ProviderCache.Valid() {
		return conversationModelInvocation{}, enterpriseconversation.ErrModelEffectInvalid
	}
	invocation := conversationModelInvocation{
		control: request.Control, mode: request.Mode, claim: claim, model: model, memory: request.Memory,
		providerCache: *request.ProviderCache, invocation: request.Invocation,
	}
	switch request.Mode {
	case enterpriseconversation.ModelEffectModeExecution:
		agentModel, ok := model.(agentsdk.ConversationAgentModel)
		if !ok || !request.Control.SupportsStream || !request.Control.SupportsToolUse {
			return conversationModelInvocation{}, conversationFailure("conflict", "model_changed")
		}
		bound, bindErr := request.ProviderCache.BindStep(*request.Step)
		if bindErr != nil {
			return conversationModelInvocation{}, fmt.Errorf("bind Conversation Model Provider cache scope: %w", bindErr)
		}
		step := agentpersistence.ConversationExecutionStep{Number: request.Scope.Step, Input: bound}
		admitted, admissionErr := s.admitConversationExecutionStep(ctx, claim, step, agentModel)
		if admissionErr != nil {
			return conversationModelInvocation{}, admissionErr
		}
		invocation.step = &admitted
		return invocation, nil
	case enterpriseconversation.ModelEffectModeReply:
		bound, bindErr := request.ProviderCache.BindRequest(*request.Request)
		if bindErr != nil {
			return conversationModelInvocation{}, fmt.Errorf("bind Conversation Model Provider cache scope: %w", bindErr)
		}
		hydrated, hydrateErr := s.hydrateConversationModelRequest(ctx, claim, bound)
		if hydrateErr != nil {
			return conversationModelInvocation{}, hydrateErr
		}
		if admissionErr := s.admitConversationModelInput(ctx, model, hydrated); admissionErr != nil {
			return conversationModelInvocation{}, admissionErr
		}
		invocation.request = &hydrated
		return invocation, nil
	case enterpriseconversation.ModelEffectModeSummary:
		bound, bindErr := request.ProviderCache.BindRequest(*request.Request)
		if bindErr != nil {
			return conversationModelInvocation{}, fmt.Errorf("bind Conversation Model Provider cache scope: %w", bindErr)
		}
		hydrated, hydrateErr := s.hydrateConversationModelRequest(ctx, claim, bound)
		if hydrateErr != nil {
			return conversationModelInvocation{}, hydrateErr
		}
		if admissionErr := s.admitConversationModelInput(ctx, model, hydrated); admissionErr != nil {
			return conversationModelInvocation{}, admissionErr
		}
		invocation.request = &hydrated
		return invocation, nil
	default:
		return conversationModelInvocation{}, enterpriseconversation.ErrModelEffectInvalid
	}
}

func (invocation conversationModelInvocation) invoke(ctx context.Context, service conversationModelInvocationDependencies) (enterpriseconversation.ModelEffectResult, error) {
	if service == nil || invocation.model == nil || !invocation.control.Valid() || !invocation.invocation.Valid() {
		return enterpriseconversation.ModelEffectResult{}, enterpriseconversation.ErrModelEffectInvalid
	}
	callCtx, cancel, err := invocation.invocation.Context(ctx)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, err
	}
	defer cancel()
	switch invocation.mode {
	case enterpriseconversation.ModelEffectModeExecution:
		if invocation.step == nil || invocation.request != nil {
			return enterpriseconversation.ModelEffectResult{}, enterpriseconversation.ErrModelEffectInvalid
		}
		result, err := withConversationModelPermit(service.conversationModelAdmissions(), invocation.control, func() (agentsdk.ConversationStepResult, error) {
			return service.invokeAdmittedConversationExecutionStep(callCtx, *invocation.step)
		})
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, err
		}
		claims, err := collectConversationModelMemoryEvidence(ctx, invocation.model, enterpriseconversation.ModelEffectRequest{Mode: invocation.mode, Control: invocation.control, ProviderCache: &invocation.providerCache, Step: &invocation.step.input, Memory: invocation.memory}, nil, &result)
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, err
		}
		return enterpriseconversation.ModelEffectResult{Mode: invocation.mode, Step: &result, MemoryClaims: claims}, nil
	case enterpriseconversation.ModelEffectModeReply:
		if invocation.request == nil || invocation.step != nil {
			return enterpriseconversation.ModelEffectResult{}, enterpriseconversation.ErrModelEffectInvalid
		}
		result, err := withConversationModelPermit(service.conversationModelAdmissions(), invocation.control, func() (agentsdk.ConversationModelResult, error) {
			return service.generateConversationReplyAttemptWithModel(callCtx, invocation.claim, *invocation.request, invocation.model)
		})
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, err
		}
		claims, err := collectConversationModelMemoryEvidence(ctx, invocation.model, enterpriseconversation.ModelEffectRequest{Mode: invocation.mode, Control: invocation.control, ProviderCache: &invocation.providerCache, Request: invocation.request, Memory: invocation.memory}, &result, nil)
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, err
		}
		return enterpriseconversation.ModelEffectResult{Mode: invocation.mode, Result: &result, MemoryClaims: claims}, nil
	case enterpriseconversation.ModelEffectModeSummary:
		if invocation.request == nil || invocation.step != nil {
			return enterpriseconversation.ModelEffectResult{}, enterpriseconversation.ErrModelEffectInvalid
		}
		result, err := withConversationModelPermit(service.conversationModelAdmissions(), invocation.control, func() (agentsdk.ConversationModelResult, error) {
			return invocation.model.GenerateConversation(callCtx, *invocation.request)
		})
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, err
		}
		claims, err := collectConversationModelMemoryEvidence(ctx, invocation.model, enterpriseconversation.ModelEffectRequest{Mode: invocation.mode, Control: invocation.control, ProviderCache: &invocation.providerCache, Request: invocation.request, Memory: invocation.memory}, &result, nil)
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, err
		}
		return enterpriseconversation.ModelEffectResult{Mode: invocation.mode, Result: &result, MemoryClaims: claims}, nil
	default:
		return enterpriseconversation.ModelEffectResult{}, enterpriseconversation.ErrModelEffectInvalid
	}
}

func (s *conversationModelUseCases) modelEffectClaim(ctx context.Context, scope enterpriseconversation.ModelEffectScope) (agentpersistence.ConversationClaim, error) {
	if s == nil || s.repo == nil {
		return agentpersistence.ConversationClaim{}, fmt.Errorf("load Conversation Model Effect claim: repository is nil")
	}
	session := conversationRunSession(ctx)
	if session == nil {
		return agentpersistence.ConversationClaim{}, fmt.Errorf("load Conversation Model Effect claim: Run session is unavailable")
	}
	lease, valid := session.Lease()
	expectedScope := enterpriseconversation.RunScopeKey(scope.Authority, scope.ConversationID)
	if !valid || lease.Namespace != enterpriseconversation.RunNamespace || lease.ScopeKey != expectedScope || lease.RunID != harness.RunID(scope.RunID) {
		return agentpersistence.ConversationClaim{}, conversationFailure("conflict", "run_changed")
	}
	if claimed, found := conversationRunClaim(ctx); found {
		if claimed.Authority != scope.Authority || claimed.Run.ID != scope.RunID || claimed.Run.ConversationID != scope.ConversationID ||
			claimed.Run.Attempt != scope.RunAttempt || claimed.Owner != lease.Fence.Owner || claimed.Fence != lease.Fence.Token {
			return agentpersistence.ConversationClaim{}, conversationFailure("conflict", "run_changed")
		}
		return claimed, nil
	}
	// Durable Effect recovery can invoke the handler outside the ordinary
	// orchestrator context. That path has no in-process claim proof and must
	// reload the current product projection before using the Session fence.
	run, err := s.repo.Run(ctx, scope.ConversationID, scope.RunID, scope.Authority)
	if err != nil {
		return agentpersistence.ConversationClaim{}, fmt.Errorf("load Conversation Model Effect run: %w", err)
	}
	if run.ID != scope.RunID || run.ConversationID != scope.ConversationID || run.Attempt != scope.RunAttempt {
		return agentpersistence.ConversationClaim{}, conversationFailure("conflict", "run_changed")
	}
	return agentpersistence.ConversationClaim{Authority: scope.Authority, Run: run, Owner: lease.Fence.Owner, Fence: lease.Fence.Token}, nil
}

func (s *conversationModelUseCases) modelForEffectControl(expected enterpriseconversation.ModelControlDescriptor) (agentsdk.ConversationModel, error) {
	actual, err := s.conversationModelControl(expected.Model.Key)
	if err != nil {
		return nil, err
	}
	if mustConversationDigest(actual) != mustConversationDigest(expected) {
		return nil, conversationFailure("conflict", "model_changed")
	}
	model := s.conversationModelByKey(expected.Model.Key)
	if model == nil {
		return nil, conversationFailure("conflict", "model_changed")
	}
	return model, nil
}

func bindConversationModelAttemptIdentity(request *agentsdk.ConversationModelRequest, step *agentsdk.ConversationStepRequest, runAttempt int, modelAttempt int) (*agentsdk.ConversationModelRequest, *agentsdk.ConversationStepRequest, string, error) {
	if (request == nil) == (step == nil) || runAttempt <= 0 || modelAttempt <= 0 {
		return nil, nil, "", fmt.Errorf("bind Conversation Model attempt identity: %w", enterpriseconversation.ErrModelEffectInvalid)
	}
	base := ""
	if request != nil {
		base = request.IdempotencyKey
	} else {
		base = step.IdempotencyKey
	}
	idempotencyKey := strings.TrimSpace(base) + fmt.Sprintf(":run-attempt:%d:model-attempt:%d", runAttempt, modelAttempt)
	if request != nil {
		bound := *request
		bound.IdempotencyKey = idempotencyKey
		return &bound, nil, idempotencyKey, nil
	}
	bound := *step
	bound.IdempotencyKey = idempotencyKey
	return nil, &bound, idempotencyKey, nil
}

func (s *conversationModelUseCases) runConversationModelEffect(ctx context.Context, command conversationModelEffectCommand) (enterpriseconversation.ModelEffectResult, error) {
	if s == nil || s.effectRuntime == nil {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("Conversation Model Effect Runtime is unavailable")
	}
	session := conversationRunSession(ctx)
	if session == nil {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("Conversation Model Effect Run session is unavailable")
	}
	claim, attempt, descriptor := command.claim, command.attempt, command.descriptor
	runAttempt := attempt.RunAttempt
	if runAttempt <= 0 {
		runAttempt = claim.Run.Attempt
	}
	control, err := s.modelControlForDescriptor(descriptor)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("resolve frozen Conversation Model control descriptor: %w", err)
	}
	routing, err := s.conversationModelRoutingDecision(descriptor, control, attempt)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, err
	}
	reasoningEffort := descriptor.DefaultReasoningEffort
	if command.request != nil {
		reasoningEffort = command.request.ReasoningEffort
	} else if command.step != nil {
		reasoningEffort = command.step.ReasoningEffort
	}
	routing.ReasoningEffort = reasoningEffort
	if !routing.Valid(control) {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("compile Conversation Model routing decision: %w", enterpriseconversation.ErrModelEffectInvalid)
	}
	memorySelection, err := enterpriseconversation.NewModelMemorySelection(command.memory)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("freeze Conversation Model Memory selection: %w", err)
	}
	attemptRequest, attemptStep, idempotencyKey, err := bindConversationModelAttemptIdentity(command.request, command.step, runAttempt, attempt.Number)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, err
	}
	workBudget := command.workBudget
	if attemptStep != nil {
		retryProjection, projectionErr := newConversationModelRetryProjection(session.State(), attempt, *attemptStep)
		if projectionErr != nil {
			return enterpriseconversation.ModelEffectResult{}, projectionErr
		}
		correctedStep, corrected, projectionErr := retryProjection.Apply(*attemptStep)
		if projectionErr != nil {
			return enterpriseconversation.ModelEffectResult{}, projectionErr
		}
		if corrected {
			contextLimit := s.conversationContextLimit(ctx)
			if correctedStep.ContextWindow != nil && correctedStep.ContextWindow.LimitBytes > 0 {
				contextLimit = correctedStep.ContextWindow.LimitBytes
			}
			correctedStep, projectionErr = s.finalizeConversationStepContext(ctx, correctedStep, contextLimit)
			if projectionErr != nil {
				return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("finalize corrected Conversation Model retry context: %w", projectionErr)
			}
		}
		attemptStep = &correctedStep
		if corrected && workBudget != nil {
			measurement, _, measurementErr := s.conversationStepInputMeasurement(ctx, *attemptStep)
			if measurementErr != nil {
				return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("measure corrected Conversation Model retry input: %w", measurementErr)
			}
			adjusted := *workBudget
			adjusted.InputTokenUpperBound = int64(measurement.InputTokenUpperBound())
			workBudget = &adjusted
		}
	}
	invocation := command.invocation
	if !invocation.Valid() {
		invocation, err = enterpriseconversation.NewModelInvocationTimeout(s.options.ExternalCallTimeout)
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("compile Conversation Model invocation boundary: %w", err)
		}
	}
	effectID := harness.EffectID("model_" + mustConversationDigest([]any{claim.Run.ID, runAttempt, attempt.Step, attempt.Number, command.mode, control}))
	// A recovered attempt must reproduce the exact original Effect input. Its
	// absolute Provider deadline is immutable even when a new worker resumes the
	// Run after that deadline; an expired attempt must settle, not gain more time.
	for _, existing := range session.State().Effects() {
		if existing.ID() != effectID {
			continue
		}
		persisted, decodeErr := enterpriseconversation.DecodeModelEffectRequest(existing.Request())
		if decodeErr != nil {
			return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("restore Conversation Model invocation boundary: %w", decodeErr)
		}
		invocation = persisted.Invocation
		break
	}
	value := enterpriseconversation.ModelEffectRequest{
		Scope: enterpriseconversation.ModelEffectScope{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
			Step: attempt.Step, RunAttempt: runAttempt, ModelAttempt: attempt.Number,
		},
		Mode: command.mode, Control: control, Routing: routing, Invocation: invocation, Memory: memorySelection,
		Request: attemptRequest, Step: attemptStep, WorkBudget: workBudget,
	}
	release := s.options.ReleaseDigest
	if !release.Valid() {
		release = harness.DevelopmentReleaseDigest()
	}
	providerCache, err := enterpriseconversation.NewModelProviderCacheScope(value, release)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("compile Conversation Model Provider cache scope: %w", err)
	}
	value.ProviderCache = &providerCache
	effect, err := enterpriseconversation.NewModelEffectRequest(effectID, idempotencyKey, value)
	if err != nil {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("compile Conversation Model Effect: %w", err)
	}
	memoryScope := enterpriseconversation.ModelMemoryProjectionScope{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
		LeaseOwner: claim.Owner, Fence: claim.Fence,
	}
	compiler := conversationModelProjectionCompiler{memory: memoryScope}
	if command.workBudget != nil {
		workScope := enterpriseconversation.WorkBudgetProjectionScope{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
			LeaseOwner: claim.Owner, Fence: claim.Fence,
		}
		compiler.workBudget = &workScope
	}
	participants := execution.EffectDecisionParticipants{Compiler: compiler}
	run, err := s.effectRuntime.RunBatch(ctx, session, []harness.EffectRequest{effect}, participants)
	if errors.Is(err, execution.ErrEffectAlreadySettled) {
		return decodeSettledConversationModelEffect(session.State(), effect.ID)
	}
	if err != nil {
		// ErrEffectExecutionFailed is returned only after EffectRuntime has
		// committed the complete settlement collection. Preserve that durable
		// proof and the sanitized failure receipt as one typed error so retry
		// admission cannot race a second inspection of the session snapshot.
		if errors.Is(err, execution.ErrEffectExecutionFailed) {
			outcomes := run.ExecutionOutcomes()
			if len(outcomes) != 1 || outcomes[0].EffectID != effect.ID || outcomes[0].Index != 0 || outcomes[0].Err == nil || !outcomes[0].Result.Valid() {
				return enterpriseconversation.ModelEffectResult{}, errors.Join(err, fmt.Errorf("Conversation Model Effect failed with an invalid settled outcome mapping"))
			}
			receipt, receiptErr := outcomes[0].Result.DurableReceipt()
			if receiptErr != nil {
				return enterpriseconversation.ModelEffectResult{}, errors.Join(err, fmt.Errorf("restore failed Conversation Model Effect %q receipt: %w", effect.ID, receiptErr))
			}
			details, decodeErr := enterpriseconversation.DecodeModelEffectFailure(receipt)
			if decodeErr != nil {
				return enterpriseconversation.ModelEffectResult{}, errors.Join(err, fmt.Errorf("decode failed Conversation Model Effect %q receipt: %w", effect.ID, decodeErr))
			}
			return enterpriseconversation.ModelEffectResult{}, &recoveredConversationModelFailure{
				details: details, cause: outcomes[0].Err, effect: effect.ID, attempt: attempt,
			}
		}
		return enterpriseconversation.ModelEffectResult{}, err
	}
	outcomes := run.ExecutionOutcomes()
	if len(outcomes) != 1 || outcomes[0].EffectID != effect.ID || outcomes[0].Index != 0 {
		return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("Conversation Model Effect outcome mapping is invalid")
	}
	if outcomes[0].Err != nil {
		return enterpriseconversation.ModelEffectResult{}, outcomes[0].Err
	}
	return enterpriseconversation.DecodeModelEffectResult(outcomes[0].Result)
}

// conversationModelRoutingDecision creates the immutable routing fact stored
// in the Model Effect input and therefore in the Run Journal. A retry changes
// only the reason: the selected key and full Control Descriptor must remain
// identical to the Run snapshot, so no Provider fallback can happen inside an
// adapter or between attempts without a new explicit Kernel protocol.
func (s *conversationModelUseCases) conversationModelRoutingDecision(descriptor agentsdk.ConversationModelDescriptor, control enterpriseconversation.ModelControlDescriptor, attempt agentsdk.ConversationModelAttempt) (enterpriseconversation.ModelRoutingDecision, error) {
	if s == nil || !control.Valid() || descriptor.Key != control.Model.Key || mustConversationDigest(descriptor) != mustConversationDigest(control.Model) || attempt.Number < 1 {
		return enterpriseconversation.ModelRoutingDecision{}, fmt.Errorf("compile Conversation Model routing decision: %w", enterpriseconversation.ErrModelEffectInvalid)
	}
	routingReason := enterpriseconversation.ModelRoutingRunSnapshot
	if descriptor.Key == "planning" {
		routingReason = enterpriseconversation.ModelRoutingPlanningSnapshot
	}
	if attempt.Number > 1 {
		routingReason = enterpriseconversation.ModelRoutingRetrySnapshot
	}
	decision := enterpriseconversation.ModelRoutingDecision{
		Reason: routingReason, SelectedKey: descriptor.Key, ReasoningEffort: descriptor.DefaultReasoningEffort,
		PolicyVersion: s.conversationModelPolicyVersion(control),
	}
	if !decision.Valid(control) {
		return enterpriseconversation.ModelRoutingDecision{}, fmt.Errorf("compile Conversation Model routing decision: %w", enterpriseconversation.ErrModelEffectInvalid)
	}
	return decision, nil
}

func decodeSettledConversationModelEffect(state harness.State, effectID harness.EffectID) (enterpriseconversation.ModelEffectResult, error) {
	for _, effect := range state.Effects() {
		if effect.ID() != effectID {
			continue
		}
		if effect.State() != harness.EffectStateSucceeded || effect.Receipt() == nil {
			failure := effect.Failure()
			receipt := effect.Receipt()
			if failure != nil && receipt != nil {
				details, err := enterpriseconversation.DecodeModelEffectFailure(*receipt)
				if err != nil {
					return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("restore failed Conversation Model Effect %q receipt: %w", effectID, err)
				}
				outcome := harness.EffectOutcomeFailed
				switch effect.State() {
				case harness.EffectStateCancelled:
					outcome = harness.EffectOutcomeCancelled
				case harness.EffectStateUncertain:
					outcome = harness.EffectOutcomeUncertain
				}
				cause, classifiedErr := harnessports.NewClassifiedEffectError(outcome, *failure, fmt.Errorf("Conversation Model Effect %q settled as %s", effectID, effect.State()))
				if classifiedErr != nil {
					return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("restore failed Conversation Model Effect %q classification: %w", effectID, classifiedErr)
				}
				operation := effect.Request().Operation
				if operation == nil {
					return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("restore failed Conversation Model Effect %q operation: missing", effectID)
				}
				return enterpriseconversation.ModelEffectResult{}, &recoveredConversationModelFailure{
					details: details, cause: cause, effect: effectID,
					attempt: agentsdk.ConversationModelAttempt{
						RunAttempt: int(operation.RunAttempt()), Step: int(operation.Step()), Number: int(operation.Attempt()),
					},
				}
			}
			if failure != nil {
				return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("Conversation Model Effect %q settled as %s: %s", effectID, effect.State(), failure.Code())
			}
			return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("Conversation Model Effect %q settled as %s", effectID, effect.State())
		}
		result, err := harnessports.NewEffectResultFromReceipt(*effect.Receipt())
		if err != nil {
			return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("restore Conversation Model Effect %q result: %w", effectID, err)
		}
		return enterpriseconversation.DecodeModelEffectResult(result)
	}
	return enterpriseconversation.ModelEffectResult{}, fmt.Errorf("settled Conversation Model Effect %q is missing", effectID)
}

var _ enterpriseconversation.ModelEffectHost = conversationModelEffectHost{}
