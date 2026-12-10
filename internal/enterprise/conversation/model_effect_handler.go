package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/enterprise/effectusage"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	modelEffectInputContract         = "enterprise.conversation.model-input"
	modelEffectAuthorizationContract = "enterprise.conversation.model-authorization"
	modelEffectPlanContract          = "enterprise.conversation.model-plan"
	modelResultContract              = "enterprise.conversation.model-result"
	modelFailureContract             = "enterprise.conversation.model-failure"
	modelUsageContract               = "enterprise.conversation.model-usage"
	modelEffectOperationScope        = "conversation.model"

	ModelEffectModeReply     = "reply"
	ModelEffectModeSummary   = "summary"
	ModelEffectModeExecution = "execution"
)

var ErrModelEffectInvalid = errors.New("conversation Model Effect invalid")

// ModelEffectScope contains the stable product identity of one model attempt.
// Variable model messages and tools stay in the immutable request snapshot;
// mutable lease/fence/status remain physical Kernel columns and are obtained
// from the current RunSession during invocation.
type ModelEffectScope struct {
	Authority      agentsdk.ConversationAuthority `json:"authority"`
	ConversationID string                         `json:"conversation_id"`
	RunID          string                         `json:"run_id"`
	Step           int                            `json:"step"`
	RunAttempt     int                            `json:"run_attempt"`
	ModelAttempt   int                            `json:"model_attempt"`
}

type ModelEffectRequest struct {
	Scope         ModelEffectScope                   `json:"scope"`
	Mode          string                             `json:"mode"`
	Control       ModelControlDescriptor             `json:"control"`
	Routing       ModelRoutingDecision               `json:"routing"`
	Invocation    ModelInvocationBoundary            `json:"invocation"`
	ProviderCache *ModelProviderCacheScope           `json:"provider_cache"`
	Request       *agentsdk.ConversationModelRequest `json:"request,omitempty"`
	Step          *agentsdk.ConversationStepRequest  `json:"step_request,omitempty"`
	Memory        *ModelMemorySelection              `json:"memory,omitempty"`
	WorkBudget    *ModelWorkBudgetReservation        `json:"work_budget,omitempty"`
}

// ModelInvocationBoundary is the durable time boundary of one Provider call.
// Planning uses an absolute deadline because its catalog/model phases share
// one budget. Ordinary model Effects use a duration that starts only when the
// Provider is invoked, so authorization and Kernel commits cannot consume the
// external-call budget. Exactly one representation must be present.
type ModelInvocationBoundary struct {
	TimeoutMilliseconds      int64 `json:"timeout_ms,omitempty"`
	DeadlineUnixMilliseconds int64 `json:"deadline_unix_ms"`
}

func NewModelInvocationTimeout(timeout time.Duration) (ModelInvocationBoundary, error) {
	value := ModelInvocationBoundary{TimeoutMilliseconds: timeout.Milliseconds()}
	if !value.Valid() {
		return ModelInvocationBoundary{}, ErrModelEffectInvalid
	}
	return value, nil
}

func NewModelInvocationBoundary(deadline time.Time) (ModelInvocationBoundary, error) {
	value := ModelInvocationBoundary{DeadlineUnixMilliseconds: deadline.UTC().UnixMilli()}
	if !value.Valid() {
		return ModelInvocationBoundary{}, ErrModelEffectInvalid
	}
	return value, nil
}

func (boundary ModelInvocationBoundary) Valid() bool {
	timeoutValid := boundary.TimeoutMilliseconds > 0 && boundary.TimeoutMilliseconds <= (5*time.Minute).Milliseconds()
	// time.UnixMilli accepts a wider range than JSON/product code should. Keep
	// the persisted value within the Go time range used by RFC3339 timestamps.
	deadlineValid := boundary.DeadlineUnixMilliseconds > 0 && boundary.DeadlineUnixMilliseconds <= 253402300799999
	return timeoutValid != deadlineValid
}

func (boundary ModelInvocationBoundary) Deadline() (time.Time, error) {
	if !boundary.Valid() || boundary.DeadlineUnixMilliseconds == 0 {
		return time.Time{}, ErrModelEffectInvalid
	}
	return time.UnixMilli(boundary.DeadlineUnixMilliseconds).UTC(), nil
}

func (boundary ModelInvocationBoundary) Context(parent context.Context) (context.Context, context.CancelFunc, error) {
	if !boundary.Valid() {
		return nil, nil, ErrModelEffectInvalid
	}
	if boundary.TimeoutMilliseconds > 0 {
		ctx, cancel := context.WithTimeout(parent, time.Duration(boundary.TimeoutMilliseconds)*time.Millisecond)
		return ctx, cancel, nil
	}
	deadline, err := boundary.Deadline()
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	return ctx, cancel, nil
}

const (
	ModelRoutingRunSnapshot      = "run_snapshot"
	ModelRoutingPlanningSnapshot = "planning_snapshot"
	ModelRoutingRetrySnapshot    = "retry_snapshot"
)

// ModelControlDescriptor is the startup-compiled, immutable execution
// contract for one model adapter. The public SDK descriptor remains the
// product-facing identity; adapter/factory and resource facts are frozen here
// so a recovered attempt cannot reinterpret the same key through a mutable
// process map.
type ModelControlDescriptor struct {
	Model              agentsdk.ConversationModelDescriptor `json:"model"`
	FactoryVersion     string                               `json:"factory_version"`
	RegistryVersion    string                               `json:"registry_version"`
	ResourceClass      string                               `json:"resource_class"`
	TokenEstimator     string                               `json:"token_estimator,omitempty"`
	MaxOutputTokens    int                                  `json:"max_output_tokens,omitempty"`
	SupportsBlock      bool                                 `json:"supports_block"`
	SupportsStream     bool                                 `json:"supports_stream"`
	SupportsToolUse    bool                                 `json:"supports_tool_use"`
	SupportsStructured bool                                 `json:"supports_structured"`
	Resources          ModelResourcePolicy                  `json:"resources"`
	Price              *agentsdk.ConversationModelPrice     `json:"price,omitempty"`
	BillingPrice       *harness.EffectPriceSnapshot         `json:"billing_price,omitempty"`
}

type ModelResourcePolicy struct {
	MaxConcurrent           int   `json:"max_concurrent"`
	RequestsPerMinute       int   `json:"requests_per_minute,omitempty"`
	CircuitFailureThreshold int   `json:"circuit_failure_threshold"`
	CircuitOpenMilliseconds int64 `json:"circuit_open_ms"`
}

func (policy ModelResourcePolicy) Valid() bool {
	return policy.MaxConcurrent > 0 && policy.MaxConcurrent <= 10_000 && policy.RequestsPerMinute >= 0 && policy.RequestsPerMinute <= 10_000_000 &&
		policy.CircuitFailureThreshold > 0 && policy.CircuitFailureThreshold <= 10_000 && policy.CircuitOpenMilliseconds > 0 && policy.CircuitOpenMilliseconds <= time.Hour.Milliseconds()
}

// ModelRoutingDecision explains why this exact adapter was selected for this
// attempt. FallbackFrom is intentionally empty until an explicit, journaled
// fallback state transition exists; adapters are not allowed to switch models.
type ModelRoutingDecision struct {
	Reason          string `json:"reason"`
	SelectedKey     string `json:"selected_key"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	PolicyVersion   string `json:"policy_version"`
	FallbackFrom    string `json:"fallback_from,omitempty"`
}

func (control ModelControlDescriptor) Valid() bool {
	_, err := modelControlDescriptorDigest(control)
	return err == nil
}

func (decision ModelRoutingDecision) Valid(control ModelControlDescriptor) bool {
	if decision.SelectedKey != control.Model.Key || decision.FallbackFrom != "" || strings.TrimSpace(decision.PolicyVersion) == "" || len(decision.PolicyVersion) > 128 {
		return false
	}
	if decision.ReasoningEffort != "" {
		found := false
		for _, effort := range control.Model.Capabilities.ReasoningEfforts {
			if effort == decision.ReasoningEffort {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	switch decision.Reason {
	case ModelRoutingRunSnapshot, ModelRoutingPlanningSnapshot, ModelRoutingRetrySnapshot:
		return true
	default:
		return false
	}
}

// ModelWorkBudgetReservation is the frozen cross-Run allowance attached to a
// delegated execution Effect. It is projected at Effect start and settled
// from the same durable Effect receipt; no product service keeps a second
// in-memory counter or parses provider Usage JSON to enforce the hard limit.
type ModelWorkBudgetReservation struct {
	InputTokenUpperBound    int64                            `json:"input_token_upper_bound"`
	MaxOutputTokens         int64                            `json:"max_output_tokens"`
	MaxDurationMilliseconds int64                            `json:"max_duration_ms"`
	Price                   *agentsdk.ConversationModelPrice `json:"price,omitempty"`
}

func (reservation ModelWorkBudgetReservation) Valid() bool {
	if reservation.InputTokenUpperBound < 1 || reservation.MaxOutputTokens < 1 || reservation.MaxDurationMilliseconds < 1 {
		return false
	}
	if reservation.Price == nil {
		return true
	}
	price := reservation.Price
	return stableEnterpriseText(price.Currency, 16) && len(price.Basis) <= 512 && !price.UpdatedAt.IsZero() &&
		!math.IsNaN(price.InputPerMillion) && !math.IsInf(price.InputPerMillion, 0) && price.InputPerMillion >= 0 && price.InputPerMillion <= 1e9 &&
		!math.IsNaN(price.OutputPerMillion) && !math.IsInf(price.OutputPerMillion, 0) && price.OutputPerMillion >= 0 && price.OutputPerMillion <= 1e9
}

// Provider continuation state is an opaque, potentially signed byte sequence.
// InputSnapshot canonicalizes JSON object keys, so storing ProviderState as a
// json.RawMessage inside the request would silently change those bytes. Keep it
// in a base64-encoded byte sidecar and restore it only after snapshot decode.
type modelEffectRequestWire struct {
	Request        ModelEffectRequest       `json:"request"`
	ProviderStates []modelProviderStateWire `json:"provider_states,omitempty"`
}

type modelProviderStateWire struct {
	Message int    `json:"message"`
	Value   []byte `json:"value"`
}

type ModelEffectResult struct {
	Mode           string                            `json:"mode"`
	Result         *agentsdk.ConversationModelResult `json:"result,omitempty"`
	Step           *agentsdk.ConversationStepResult  `json:"step_result,omitempty"`
	MemoryClaims   *ModelMemoryEvidenceClaims        `json:"-"`
	MemoryEvidence *ModelMemoryEvidence              `json:"memory_evidence,omitempty"`
}

// ModelEffectHost is implemented by the application adapter. Prepare validates
// and freezes an authorization revision without recording Provider release;
// Reauthorize runs immediately before Invoke and records that final release.
// Invoke owns provider streaming/progress projection but cannot bypass the
// Handler's immutable model identity or run scope.
type ModelEffectHost interface {
	AuthorizeConversationModelEffect(context.Context, ModelEffectRequest) (ModelEffectAuthorization, error)
	ReauthorizeConversationModelEffect(context.Context, ModelEffectRequest) (ModelEffectAuthorization, error)
	InvokeConversationModelEffect(context.Context, ModelEffectRequest) (ModelEffectResult, error)
}

type ModelEffectAuthorization struct {
	Revision string
}

func (authorization ModelEffectAuthorization) Valid() bool {
	return stableEnterpriseText(authorization.Revision, 255)
}

type modelEffectAuthorizationWire struct {
	Granted                  bool           `json:"granted"`
	DescriptorDigest         harness.Digest `json:"descriptor_digest"`
	ProviderCacheScopeSHA256 harness.Digest `json:"provider_cache_scope_sha256"`
	FailureClass             string         `json:"failure_class,omitempty"`
	FailureCode              string         `json:"failure_code,omitempty"`
	Retryable                bool           `json:"retryable,omitempty"`
}

type modelResultWire struct {
	Mode           string                            `json:"mode"`
	Result         *agentsdk.ConversationModelResult `json:"result,omitempty"`
	Step           *agentsdk.ConversationStepResult  `json:"step_result,omitempty"`
	ProviderState  []byte                            `json:"provider_state,omitempty"`
	MemoryEvidence *ModelMemoryEvidence              `json:"memory_evidence,omitempty"`
}

type modelFailureWire struct {
	ErrorCode              string `json:"error_code"`
	Retryable              bool   `json:"retryable"`
	RetryAfterMilliseconds int64  `json:"retry_after_ms,omitempty"`
}

type modelEffectHandler struct {
	descriptor   harnessports.EffectDescriptor
	modelControl ModelControlDescriptor
	modelDigest  harness.Digest
	host         ModelEffectHost
}

type modelInvocationNotStartedError struct{ cause error }

func (failure *modelInvocationNotStartedError) Error() string {
	if failure == nil || failure.cause == nil {
		return "Conversation Model invocation was not started"
	}
	return failure.cause.Error()
}

func (failure *modelInvocationNotStartedError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func (*modelInvocationNotStartedError) ModelInvocationStarted() bool { return false }

func ModelEffectHandlerKey(control ModelControlDescriptor) (string, error) {
	digest, err := modelControlDescriptorDigest(control)
	if err != nil {
		return "", err
	}
	return "conversation_model." + string(digest)[:32], nil
}

func NewModelEffectHandler(control ModelControlDescriptor, host ModelEffectHost) (harnessports.EffectHandler, error) {
	results := CompileModelEffectHandlers([]ModelControlDescriptor{control}, host)
	if len(results) != 1 || results[0].Err != nil {
		if len(results) == 1 {
			return nil, results[0].Err
		}
		return nil, ErrModelEffectInvalid
	}
	return results[0].Handler, nil
}

type ModelEffectHandlerCompilation struct {
	Index    int
	ModelKey string
	Handler  harnessports.EffectHandler
	Err      error
}

func CompileModelEffectHandlers(controls []ModelControlDescriptor, host ModelEffectHost) []ModelEffectHandlerCompilation {
	results := make([]ModelEffectHandlerCompilation, len(controls))
	for index, control := range controls {
		result := ModelEffectHandlerCompilation{Index: index, ModelKey: control.Model.Key}
		if host == nil {
			result.Err = fmt.Errorf("model_handlers[%d].%s: %w", index, control.Model.Key, ErrModelEffectInvalid)
			results[index] = result
			continue
		}
		digest, err := modelControlDescriptorDigest(control)
		if err != nil {
			result.Err = fmt.Errorf("model_handlers[%d].%s: %w", index, control.Model.Key, errors.Join(ErrModelEffectInvalid, err))
			results[index] = result
			continue
		}
		key := "conversation_model." + string(digest)[:32]
		effectDescriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
			Kind: harness.EffectKindModel, HandlerKey: key, Version: "1", ResourceClass: "model." + string(digest)[:24],
			// A generated response is nondeterministic and billable. A stable
			// request key identifies one attempt but does not make another Provider
			// invocation equivalent, so the Handler must not advertise automatic
			// retry or reconciliation. Recovery starts a new product Run attempt;
			// a future Provider operation lookup can add side-effect-free Inspect.
			Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyNone,
			CommitPoint: "provider_request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		})
		if err != nil {
			result.Err = fmt.Errorf("model_handlers[%d].%s: %w", index, control.Model.Key, errors.Join(ErrModelEffectInvalid, err))
			results[index] = result
			continue
		}
		result.Handler = &modelEffectHandler{descriptor: effectDescriptor, modelControl: cloneModelControlDescriptor(control), modelDigest: digest, host: host}
		results[index] = result
	}
	return results
}

func NewModelEffectHandlers(controls []ModelControlDescriptor, host ModelEffectHost) ([]harnessports.EffectHandler, error) {
	results := CompileModelEffectHandlers(controls, host)
	handlers := make([]harnessports.EffectHandler, 0, len(results))
	diagnostics := make([]error, 0)
	for _, result := range results {
		if result.Err != nil {
			diagnostics = append(diagnostics, result.Err)
			continue
		}
		handlers = append(handlers, result.Handler)
	}
	if len(diagnostics) != 0 {
		return nil, errors.Join(append([]error{ErrModelEffectInvalid}, diagnostics...)...)
	}
	return handlers, nil
}

func NewModelEffectRequest(effectID harness.EffectID, idempotencyKey string, request ModelEffectRequest) (harness.EffectRequest, error) {
	if !validModelEffectRequest(request) || request.ProviderCache == nil || !request.ProviderCache.Pending() {
		return harness.EffectRequest{}, ErrModelEffectInvalid
	}
	key, err := ModelEffectHandlerKey(request.Control)
	if err != nil {
		return harness.EffectRequest{}, errors.Join(ErrModelEffectInvalid, err)
	}
	input, err := freezeModelEffectRequest(modelEffectInputContract, request)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrModelEffectInvalid, err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: modelEffectOperationScope, Kind: request.Mode, RunAttempt: uint32(request.Scope.RunAttempt),
		Step: int32(request.Scope.Step), Attempt: uint32(request.Scope.ModelAttempt),
	})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile operation: %w", ErrModelEffectInvalid, err)
	}
	reservationSpec := harness.BudgetUsageSpec{ModelAttempts: 1}
	if request.Mode == ModelEffectModeExecution {
		reservationSpec.Steps = 1
		reservationSpec.OutputTokens = int64(request.Step.MaxOutputTokens)
		if request.WorkBudget != nil {
			reservationSpec.InputTokens = request.WorkBudget.InputTokenUpperBound
			reservationSpec.OutputTokens = request.WorkBudget.MaxOutputTokens
			reservationSpec.DurationMilliseconds = request.WorkBudget.MaxDurationMilliseconds
		}
	}
	reservation, err := harness.NewBudgetUsage(reservationSpec)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile budget reservation: %w", ErrModelEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindModel,
		HandlerKey: key, HandlerVersion: "1", Operation: &operation, Price: cloneEffectPrice(request.Control.BillingPrice), Reservation: reservation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrModelEffectInvalid
	}
	return effect, nil
}

func DecodeModelEffectRequest(effect harness.EffectRequest) (ModelEffectRequest, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindModel || effect.HandlerVersion != "1" || effect.Operation == nil || effect.Input.Contract() != modelEffectInputContract || effect.Input.Version() != 1 {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	request, err := decodeModelEffectRequest(effect.Input)
	if err != nil {
		return ModelEffectRequest{}, fmt.Errorf("%w: decode input: %w", ErrModelEffectInvalid, err)
	}
	key, err := ModelEffectHandlerKey(request.Control)
	if err != nil || key != effect.HandlerKey || !validModelEffectRequest(request) || request.ProviderCache == nil || !request.ProviderCache.Pending() || !modelEffectOperationMatches(*effect.Operation, request) || !effectPriceMatches(effect.Price, request.Control.BillingPrice) {
		return ModelEffectRequest{}, errors.Join(ErrModelEffectInvalid, err)
	}
	return request, nil
}

func modelEffectOperationMatches(operation harness.EffectOperation, request ModelEffectRequest) bool {
	return operation.Valid() && operation.Scope() == modelEffectOperationScope && operation.Kind() == request.Mode &&
		operation.RunAttempt() == uint32(request.Scope.RunAttempt) && operation.Step() == int32(request.Scope.Step) &&
		operation.Attempt() == uint32(request.Scope.ModelAttempt)
}

func freezeModelEffectRequest(contract string, request ModelEffectRequest) (harness.InputSnapshot, error) {
	wire := modelEffectRequestWire{Request: request}
	if request.Step != nil {
		step := *request.Step
		step.Messages = append([]agentsdk.ConversationStepMessage(nil), request.Step.Messages...)
		for index := range step.Messages {
			state := step.Messages[index].ProviderState
			if len(state) == 0 {
				continue
			}
			if !json.Valid(state) {
				return harness.InputSnapshot{}, ErrModelEffectInvalid
			}
			wire.ProviderStates = append(wire.ProviderStates, modelProviderStateWire{Message: index, Value: append([]byte(nil), state...)})
			step.Messages[index].ProviderState = nil
		}
		wire.Request.Step = &step
	}
	return harness.FreezeInputSnapshot(contract, 1, wire)
}

func decodeModelEffectRequest(snapshot harness.InputSnapshot) (ModelEffectRequest, error) {
	var wire modelEffectRequestWire
	if err := json.Unmarshal(snapshot.Payload(), &wire); err != nil {
		return ModelEffectRequest{}, err
	}
	if wire.Request.Step == nil {
		if len(wire.ProviderStates) != 0 {
			return ModelEffectRequest{}, ErrModelEffectInvalid
		}
		return wire.Request, nil
	}
	step := *wire.Request.Step
	step.Messages = append([]agentsdk.ConversationStepMessage(nil), wire.Request.Step.Messages...)
	seen := make(map[int]bool, len(wire.ProviderStates))
	for index := range step.Messages {
		if len(step.Messages[index].ProviderState) > 0 {
			return ModelEffectRequest{}, ErrModelEffectInvalid
		}
	}
	for _, state := range wire.ProviderStates {
		if state.Message < 0 || state.Message >= len(step.Messages) || seen[state.Message] || len(state.Value) == 0 || !json.Valid(state.Value) {
			return ModelEffectRequest{}, ErrModelEffectInvalid
		}
		seen[state.Message] = true
		step.Messages[state.Message].ProviderState = append(json.RawMessage(nil), state.Value...)
	}
	wire.Request.Step = &step
	return wire.Request, nil
}

func (handler *modelEffectHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *modelEffectHandler) Prepare(ctx context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	request, err := handler.decodeRequest(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	authorizationValue, err := handler.host.AuthorizeConversationModelEffect(ctx, request)
	if err != nil {
		if denial, ok := modelEffectAuthorizationDenial(err); ok {
			return handler.prepareDenied(effect, request, denial)
		}
		return harness.PreparedEffect{}, classifyModelEffectError("authorize Model Effect", err)
	}
	if !authorizationValue.Valid() || request.ProviderCache == nil {
		return harness.PreparedEffect{}, classifyModelEffectError("authorize Model Effect", ErrModelEffectInvalid)
	}
	boundCache, err := request.ProviderCache.BindAuthorization(authorizationValue.Revision)
	if err != nil {
		return harness.PreparedEffect{}, classifyModelEffectError("bind Model Provider cache authorization", err)
	}
	request.ProviderCache = &boundCache
	authorization, err := harness.FreezeInputSnapshot(modelEffectAuthorizationContract, 1, modelEffectAuthorizationWire{
		Granted: true, DescriptorDigest: handler.modelDigest, ProviderCacheScopeSHA256: boundCache.ProviderNamespaceSHA256,
	})
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze authorization: %w", ErrModelEffectInvalid, err)
	}
	plan, err := freezeModelEffectRequest(modelEffectPlanContract, request)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrModelEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorization, plan)
}

func (handler *modelEffectHandler) prepareDenied(effect harness.EffectRequest, request ModelEffectRequest, denial modelEffectAuthorizationWire) (harness.PreparedEffect, error) {
	denial.DescriptorDigest = handler.modelDigest
	authorization, err := harness.FreezeInputSnapshot(modelEffectAuthorizationContract, 1, denial)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze denied authorization: %w", ErrModelEffectInvalid, err)
	}
	plan, err := freezeModelEffectRequest(modelEffectPlanContract, request)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze denied plan: %w", ErrModelEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorization, plan)
}

func (handler *modelEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.invoke(ctx, prepared)
}

func (handler *modelEffectHandler) invoke(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	request, preparedAuthorization, err := handler.decodePlan(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	if !preparedAuthorization.Granted {
		cause, causeErr := preparedAuthorization.denialError()
		if causeErr != nil {
			return harnessports.EffectResult{}, causeErr
		}
		return compileModelEffectFailure("settle denied Model Effect", request.Mode, 1, &modelInvocationNotStartedError{cause: cause})
	}
	authorization, err := handler.host.ReauthorizeConversationModelEffect(ctx, request)
	if err != nil {
		return compileModelEffectFailure("reauthorize Model Effect", request.Mode, 1, &modelInvocationNotStartedError{cause: err})
	}
	if !authorization.Valid() || request.ProviderCache == nil || !request.ProviderCache.MatchesAuthorization(authorization.Revision) {
		cause := &agentsdk.Error{Class: "forbidden", Code: "agent.conversation.execution_access_denied"}
		return compileModelEffectFailure("reauthorize Model Effect cache scope", request.Mode, 1, &modelInvocationNotStartedError{cause: cause})
	}
	startedAt := time.Now()
	result, err := handler.host.InvokeConversationModelEffect(ctx, request)
	duration := time.Since(startedAt).Milliseconds()
	if duration < 1 {
		duration = 1
	}
	if err != nil {
		// The returned classified error retains the original Go cause. The
		// Application worker owns the single request-bound log record; this
		// Enterprise adapter only persists bounded failure metadata.
		return compileModelEffectFailure("invoke Model Effect", request.Mode, duration, err)
	}
	return compileModelEffectResult(prepared.Request().ID, request, duration, result)
}

// NormalizeModelFailureDetails is the single provider-error sanitization
// boundary shared by the Effect receipt and retry policy. Provider text and
// provider-owned arbitrary codes never cross this boundary.
func NormalizeModelFailureDetails(cause error) agentsdk.ConversationModelFailureDetails {
	if cause == nil || errors.Is(cause, context.Canceled) {
		return agentsdk.ConversationModelFailureDetails{}
	}
	details := agentsdk.ConversationModelFailureDetails{ErrorCode: normalizedModelFailureCode(cause, "provider_failed")}
	var provider agentsdk.ConversationModelFailureProvider
	if errors.As(cause, &provider) {
		provided := provider.ConversationModelFailureDetails()
		details.Retryable, details.RetryAfter, details.Usage = provided.Retryable, provided.RetryAfter, provided.Usage
		if code := strings.TrimSpace(provided.ErrorCode); validNormalizedModelFailureCode(code) {
			details.ErrorCode = code
		}
		if details.RetryAfter < 0 {
			details.RetryAfter = 0
		} else if details.RetryAfter > time.Hour {
			details.RetryAfter = time.Hour
		}
		return details
	}
	var coded *agentsdk.Error
	if errors.As(cause, &coded) {
		details.Retryable = coded.Retryable
	}
	return details
}

func compileModelEffectFailure(operation, mode string, durationMilliseconds int64, cause error) (harnessports.EffectResult, error) {
	classified := classifyModelEffectError(operation, cause)
	var executionError harnessports.EffectExecutionError
	if !errors.As(classified, &executionError) {
		return harnessports.EffectResult{}, classified
	}
	details := NormalizeModelFailureDetails(cause)
	if details.ErrorCode == "" {
		details.ErrorCode = executionError.EffectFailure().Code()
	}
	receipt, err := harness.FreezeInputSnapshot(modelFailureContract, 1, modelFailureWire{
		ErrorCode: details.ErrorCode, Retryable: details.Retryable, RetryAfterMilliseconds: details.RetryAfter.Milliseconds(),
	})
	if err != nil {
		return harnessports.EffectResult{}, errors.Join(classified, fmt.Errorf("%w: freeze failure receipt: %w", ErrModelEffectInvalid, err))
	}
	modelAttempts := int64(1)
	var invocation interface{ ModelInvocationStarted() bool }
	if errors.As(cause, &invocation) && !invocation.ModelInvocationStarted() {
		modelAttempts = 0
	}
	base := harness.EffectUsageSpec{ModelAttempts: modelAttempts, DurationMilliseconds: max(int64(1), durationMilliseconds)}
	if mode == ModelEffectModeExecution && modelAttempts > 0 {
		base.Steps = 1
	}
	usage, err := effectusage.FromMapWithBase(modelUsageContract, details.Usage, base)
	if err != nil {
		return harnessports.EffectResult{}, errors.Join(classified, fmt.Errorf("%w: freeze failure usage: %w", ErrModelEffectInvalid, err))
	}
	failure := executionError.EffectFailure()
	result, err := harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
		Outcome: executionError.EffectOutcome(), Receipt: receipt, Usage: usage, Failure: &failure,
	})
	if err != nil {
		return harnessports.EffectResult{}, errors.Join(classified, fmt.Errorf("compile Model Effect failure receipt: %w", err))
	}
	return result, classified
}

// DecodeModelEffectFailure restores only sanitized, bounded failure metadata
// from a durable failed/cancelled Effect receipt.
func DecodeModelEffectFailure(receipt harness.EffectReceipt) (agentsdk.ConversationModelFailureDetails, error) {
	if !receipt.Valid() || receipt.Result().Contract() != modelFailureContract || receipt.Result().Version() != 1 {
		return agentsdk.ConversationModelFailureDetails{}, ErrModelEffectInvalid
	}
	var wire modelFailureWire
	if err := json.Unmarshal(receipt.Result().Payload(), &wire); err != nil {
		return agentsdk.ConversationModelFailureDetails{}, fmt.Errorf("%w: decode failure receipt: %w", ErrModelEffectInvalid, err)
	}
	if !validNormalizedModelFailureCode(wire.ErrorCode) || wire.RetryAfterMilliseconds < 0 || wire.RetryAfterMilliseconds > time.Hour.Milliseconds() {
		return agentsdk.ConversationModelFailureDetails{}, ErrModelEffectInvalid
	}
	details := agentsdk.ConversationModelFailureDetails{
		ErrorCode: wire.ErrorCode, Retryable: wire.Retryable, RetryAfter: time.Duration(wire.RetryAfterMilliseconds) * time.Millisecond,
	}
	if usage := receipt.Usage(); usage != nil {
		value, err := effectusage.DecodeMap(usage, modelUsageContract)
		if err != nil {
			return agentsdk.ConversationModelFailureDetails{}, fmt.Errorf("%w: decode failure usage: %w", ErrModelEffectInvalid, err)
		}
		details.Usage = value
	}
	return details, nil
}

func (handler *modelEffectHandler) decodeRequest(effect harness.EffectRequest) (ModelEffectRequest, error) {
	if !effect.Valid() || effect.HandlerKey != handler.descriptor.HandlerKey() || effect.HandlerVersion != handler.descriptor.Version() {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	request, err := DecodeModelEffectRequest(effect)
	if err != nil {
		return ModelEffectRequest{}, err
	}
	if !handler.accepts(request) {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	return request, nil
}

func (handler *modelEffectHandler) decodePlan(prepared harness.PreparedEffect) (ModelEffectRequest, modelEffectAuthorizationWire, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Authorization().Contract() != modelEffectAuthorizationContract || prepared.Authorization().Version() != 1 || prepared.Plan().Contract() != modelEffectPlanContract || prepared.Plan().Version() != 1 {
		return ModelEffectRequest{}, modelEffectAuthorizationWire{}, ErrModelEffectInvalid
	}
	var authorization modelEffectAuthorizationWire
	if err := json.Unmarshal(prepared.Authorization().Payload(), &authorization); err != nil {
		return ModelEffectRequest{}, modelEffectAuthorizationWire{}, fmt.Errorf("%w: decode authorization: %w", ErrModelEffectInvalid, err)
	}
	if authorization.DescriptorDigest != handler.modelDigest {
		return ModelEffectRequest{}, modelEffectAuthorizationWire{}, ErrModelEffectInvalid
	}
	request, err := decodeModelEffectRequest(prepared.Plan())
	if err != nil {
		return ModelEffectRequest{}, modelEffectAuthorizationWire{}, fmt.Errorf("%w: decode plan: %w", ErrModelEffectInvalid, err)
	}
	if !handler.accepts(request) || request.ProviderCache == nil {
		return ModelEffectRequest{}, modelEffectAuthorizationWire{}, ErrModelEffectInvalid
	}
	if authorization.Granted {
		if authorization.FailureClass != "" || authorization.FailureCode != "" || authorization.Retryable || !authorization.ProviderCacheScopeSHA256.Valid() || !request.ProviderCache.Valid() || request.ProviderCache.ProviderNamespaceSHA256 != authorization.ProviderCacheScopeSHA256 {
			return ModelEffectRequest{}, modelEffectAuthorizationWire{}, ErrModelEffectInvalid
		}
		return request, authorization, nil
	}
	if authorization.ProviderCacheScopeSHA256 != "" || !request.ProviderCache.Pending() {
		return ModelEffectRequest{}, modelEffectAuthorizationWire{}, ErrModelEffectInvalid
	}
	if !authorization.validDenial() {
		return ModelEffectRequest{}, modelEffectAuthorizationWire{}, ErrModelEffectInvalid
	}
	return request, authorization, nil
}

func modelEffectAuthorizationDenial(cause error) (modelEffectAuthorizationWire, bool) {
	var coded *agentsdk.Error
	if !errors.As(cause, &coded) {
		return modelEffectAuthorizationWire{}, false
	}
	code := strings.TrimPrefix(strings.TrimSpace(coded.Code), "agent.conversation.")
	if !validModelEffectAuthorizationFailure(coded.Class, code) {
		return modelEffectAuthorizationWire{}, false
	}
	return modelEffectAuthorizationWire{FailureClass: string(coded.Class), FailureCode: code, Retryable: coded.Retryable}, true
}

func (authorization modelEffectAuthorizationWire) denialError() (*agentsdk.Error, error) {
	class := agentsdk.ErrorClass(strings.TrimSpace(authorization.FailureClass))
	code := strings.TrimSpace(authorization.FailureCode)
	if !authorization.validDenial() {
		return nil, ErrModelEffectInvalid
	}
	return &agentsdk.Error{Class: class, Code: "agent.conversation." + code, Retryable: authorization.Retryable}, nil
}

func (authorization modelEffectAuthorizationWire) validDenial() bool {
	class := agentsdk.ErrorClass(strings.TrimSpace(authorization.FailureClass))
	code := strings.TrimSpace(authorization.FailureCode)
	return !authorization.Granted && validModelEffectAuthorizationFailure(class, code)
}

func validModelEffectAuthorizationFailure(class agentsdk.ErrorClass, code string) bool {
	switch code {
	case "execution_access_denied", "collaboration_access_denied":
		return class == agentsdk.ErrorClassForbidden
	case "execution_authorization_unavailable", "collaboration_authorization_unavailable":
		return class == agentsdk.ErrorClassUnavailable
	default:
		return false
	}
}

func (handler *modelEffectHandler) accepts(request ModelEffectRequest) bool {
	digest, err := modelControlDescriptorDigest(request.Control)
	return err == nil && digest == handler.modelDigest && validModelEffectRequest(request)
}

func compileModelEffectResult(effectID harness.EffectID, request ModelEffectRequest, durationMilliseconds int64, result ModelEffectResult) (harnessports.EffectResult, error) {
	if result.Mode != request.Mode || result.MemoryEvidence != nil || !validModelEffectResult(result) {
		return harnessports.EffectResult{}, newModelClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "model_result_invalid", ErrModelEffectInvalid)
	}
	wire := modelResultWire{Mode: result.Mode, Result: cloneConversationModelResult(result.Result), Step: cloneConversationStepResult(result.Step)}
	if wire.Step != nil && len(wire.Step.Message.ProviderState) > 0 {
		wire.ProviderState = append([]byte(nil), wire.Step.Message.ProviderState...)
		wire.Step.Message.ProviderState = nil
	}
	usage := map[string]any(nil)
	if wire.Result != nil {
		usage, wire.Result.Usage = wire.Result.Usage, nil
	} else {
		usage, wire.Step.Usage = wire.Step.Usage, nil
	}
	resultDigest, digestErr := modelMemoryOutputDigest(result.Mode, wire.Result, wire.Step)
	if digestErr != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: digest result: %w", ErrModelEffectInvalid, digestErr)
	}
	wire.MemoryEvidence, digestErr = sealModelMemoryEvidence(request, effectID, resultDigest, result.MemoryClaims)
	if digestErr != nil {
		return harnessports.EffectResult{}, newModelClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "model_memory_evidence_invalid", digestErr)
	}
	receipt, err := harness.FreezeInputSnapshot(modelResultContract, 1, wire)
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze result: %w", ErrModelEffectInvalid, err)
	}
	base := harness.EffectUsageSpec{ModelAttempts: 1, DurationMilliseconds: max(int64(1), durationMilliseconds)}
	if request.Mode == ModelEffectModeExecution {
		base.Steps = 1
	}
	usageSnapshot, usageErr := effectusage.FromMapWithBase(modelUsageContract, usage, base)
	if usageErr != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze usage: %w", ErrModelEffectInvalid, usageErr)
	}
	return harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{Outcome: harness.EffectOutcomeSucceeded, Receipt: receipt, Usage: usageSnapshot})
}

func DecodeModelEffectResult(result harnessports.EffectResult) (ModelEffectResult, error) {
	if !result.Valid() || result.Outcome() != harness.EffectOutcomeSucceeded || result.Receipt().Contract() != modelResultContract || result.Receipt().Version() != 1 {
		return ModelEffectResult{}, ErrModelEffectInvalid
	}
	var wire modelResultWire
	if err := json.Unmarshal(result.Receipt().Payload(), &wire); err != nil {
		return ModelEffectResult{}, fmt.Errorf("%w: decode result: %w", ErrModelEffectInvalid, err)
	}
	if usage := result.Usage(); usage != nil {
		value, err := effectusage.DecodeMap(usage, modelUsageContract)
		if err != nil {
			return ModelEffectResult{}, fmt.Errorf("%w: decode usage: %w", ErrModelEffectInvalid, err)
		}
		if wire.Result != nil {
			wire.Result.Usage = value
		} else if wire.Step != nil {
			wire.Step.Usage = value
		}
	}
	if len(wire.ProviderState) > 0 {
		if wire.Step == nil || len(wire.Step.Message.ProviderState) > 0 {
			return ModelEffectResult{}, ErrModelEffectInvalid
		}
		wire.Step.Message.ProviderState = append(json.RawMessage(nil), wire.ProviderState...)
	}
	decoded := ModelEffectResult{Mode: wire.Mode, Result: wire.Result, Step: wire.Step, MemoryEvidence: wire.MemoryEvidence}
	if !validModelEffectResult(decoded) {
		return ModelEffectResult{}, ErrModelEffectInvalid
	}
	return decoded, nil
}

func validModelEffectRequest(request ModelEffectRequest) bool {
	scope := request.Scope
	if !scope.Authority.Known || !stableEnterpriseText(scope.Authority.RuntimeID, 255) || !stableEnterpriseText(scope.Authority.TenantID, 255) || !stableEnterpriseText(scope.Authority.UserID, 255) || !stableEnterpriseText(scope.ConversationID, 96) || !stableEnterpriseText(scope.RunID, 255) || scope.Step < -4096 || scope.Step > 4096 || scope.RunAttempt <= 0 || scope.RunAttempt > 1_000_000 || scope.ModelAttempt <= 0 || scope.ModelAttempt > 1024 {
		return false
	}
	if _, err := modelControlDescriptorDigest(request.Control); err != nil || !request.Routing.Valid(request.Control) || !request.Invocation.Valid() {
		return false
	}
	if !validModelMemorySelectionBinding(request) {
		return false
	}
	if request.ProviderCache == nil || !request.ProviderCache.Pending() && !request.ProviderCache.Valid() {
		return false
	}
	switch request.Mode {
	case ModelEffectModeReply, ModelEffectModeSummary:
		return request.Request != nil && request.Step == nil && request.WorkBudget == nil && request.Request.MaxOutputBytes > 0 &&
			request.Request.ReasoningEffort == request.Routing.ReasoningEffort && stableEnterpriseText(request.Request.IdempotencyKey, 255)
	case ModelEffectModeExecution:
		return request.Control.SupportsStream && request.Control.SupportsToolUse && request.Request == nil && request.Step != nil && (request.WorkBudget == nil || request.WorkBudget.Valid()) &&
			request.Step.ReasoningEffort == request.Routing.ReasoningEffort && request.Step.MaxOutputBytes > 0 && request.Step.MaxArgumentBytes > 0 &&
			request.Step.MaxToolCalls > 0 && stableEnterpriseText(request.Step.IdempotencyKey, 255)
	default:
		return false
	}
}

func validModelEffectResult(result ModelEffectResult) bool {
	if result.MemoryClaims != nil && result.MemoryEvidence != nil || result.MemoryClaims != nil && !result.MemoryClaims.Valid() || result.MemoryEvidence != nil && !result.MemoryEvidence.Valid() {
		return false
	}
	switch result.Mode {
	case ModelEffectModeReply, ModelEffectModeSummary:
		return result.Result != nil && result.Step == nil && len(result.Result.Content) <= 16<<20
	case ModelEffectModeExecution:
		if result.Result != nil || result.Step == nil || result.Step.FinishReason != "stop" && result.Step.FinishReason != "tool_calls" || len(result.Step.Message.Content) > 16<<20 || len(result.Step.Message.ToolCalls) > 128 {
			return false
		}
		return true
	default:
		return false
	}
}

func modelDescriptorDigest(descriptor agentsdk.ConversationModelDescriptor) (harness.Digest, error) {
	if !stableEnterpriseText(descriptor.Key, 128) || descriptor.Capabilities.ContextTokenLimit < 0 || !stableOptionalEnterpriseText(descriptor.DefaultReasoningEffort, 32) || !stableOptionalEnterpriseText(descriptor.Identity.Provider, 128) || !stableOptionalEnterpriseText(descriptor.Identity.Protocol, 128) || !stableOptionalEnterpriseText(descriptor.Identity.Model, 255) || !stableOptionalEnterpriseText(descriptor.Identity.Fingerprint, 255) {
		return "", ErrModelEffectInvalid
	}
	seen := make(map[string]bool, len(descriptor.Capabilities.ReasoningEfforts))
	for _, effort := range descriptor.Capabilities.ReasoningEfforts {
		if !stableEnterpriseText(effort, 32) || seen[effort] {
			return "", ErrModelEffectInvalid
		}
		seen[effort] = true
	}
	raw, err := json.Marshal(descriptor)
	if err != nil {
		return "", fmt.Errorf("encode Model descriptor: %w", err)
	}
	return harness.NewDigest(raw), nil
}

func modelControlDescriptorDigest(control ModelControlDescriptor) (harness.Digest, error) {
	if _, err := modelDescriptorDigest(control.Model); err != nil {
		return "", err
	}
	if !stableEnterpriseText(control.FactoryVersion, 128) || !stableEnterpriseText(control.RegistryVersion, 128) ||
		!stableEnterpriseText(control.ResourceClass, 128) || !control.SupportsBlock ||
		control.MaxOutputTokens < 0 || control.MaxOutputTokens > 100_000_000 ||
		(control.Model.Capabilities.ContextTokenLimit > 0 && (control.TokenEstimator == "" || control.MaxOutputTokens < 1)) ||
		!stableOptionalEnterpriseText(control.TokenEstimator, 128) ||
		control.SupportsToolUse && !control.SupportsStream ||
		control.SupportsStructured != control.Model.Capabilities.StructuredOutput || !control.Resources.Valid() {
		return "", ErrModelEffectInvalid
	}
	if control.Price != nil {
		price := control.Price
		if !stableEnterpriseText(price.Currency, 16) || !stableEnterpriseText(price.Basis, 512) || price.UpdatedAt.IsZero() ||
			math.IsNaN(price.InputPerMillion) || math.IsInf(price.InputPerMillion, 0) || price.InputPerMillion < 0 || price.InputPerMillion > 1e9 ||
			math.IsNaN(price.OutputPerMillion) || math.IsInf(price.OutputPerMillion, 0) || price.OutputPerMillion < 0 || price.OutputPerMillion > 1e9 {
			return "", ErrModelEffectInvalid
		}
	}
	if control.BillingPrice != nil && !control.BillingPrice.Valid() {
		return "", ErrModelEffectInvalid
	}
	raw, err := json.Marshal(control)
	if err != nil {
		return "", fmt.Errorf("encode Model control descriptor: %w", err)
	}
	return harness.NewDigest(raw), nil
}

func classifyModelEffectError(operation string, cause error) error {
	if cause == nil {
		return nil
	}
	outcome, class, code := harness.EffectOutcomeFailed, harness.FailureClassTerminal, "model_provider_failed"
	switch {
	case errors.Is(cause, context.Canceled):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassCanceled, "model_cancelled"
	case errors.Is(cause, context.DeadlineExceeded):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassDeadline, "model_timeout"
	default:
		var provider agentsdk.ConversationModelFailureProvider
		if errors.As(cause, &provider) && provider.ConversationModelFailureDetails().Retryable {
			class, code = harness.FailureClassRetryable, "model_unavailable"
		}
		var coded *agentsdk.Error
		if errors.As(cause, &coded) {
			switch coded.Class {
			case "bad_request", "conflict":
				class, code = harness.FailureClassInvalidContract, "model_request_invalid"
			case "forbidden":
				class, code = harness.FailureClassAuthorization, "model_access_denied"
			case "unavailable", "rate_limited":
				class, code = harness.FailureClassRetryable, "model_unavailable"
			}
		}
	}
	return newModelClassifiedError(outcome, class, code, fmt.Errorf("%s: %w", operation, cause))
}

func normalizedModelFailureCode(cause error, fallback string) string {
	if errors.Is(cause, context.DeadlineExceeded) {
		return "provider_timeout"
	}
	var coded *agentsdk.Error
	if errors.As(cause, &coded) {
		code := strings.TrimPrefix(coded.Code, "agent.conversation.")
		if validNormalizedModelFailureCode(code) {
			return code
		}
	}
	return fallback
}

func validNormalizedModelFailureCode(code string) bool {
	switch code {
	case "execution_access_denied", "execution_authorization_unavailable", "collaboration_access_denied", "collaboration_authorization_unavailable",
		"source_access_unavailable", "source_reference_invalid", "source_read_unavailable", "source_limit_exceeded", "source_snapshot_changed", "delegation_source_not_released", "dependency_source_unavailable",
		"agent_changed", "agent_disabled", "agent_snapshot_invalid", "agent_model_unavailable", "agent_model_capabilities_invalid", "reasoning_effort_unsupported", "delegation_superseded", "model_changed", "lifecycle_changed", "lifecycle_extension_failed", "execution_limit", "execution_context_exceeded", "interactive_output_schema_invalid", "interactive_output_invalid", "tool_catalog_invalid", "tool_access_denied", "tool_unavailable", "tool_availability_failed", "tool_changed", "tool_confirmation_required", "tool_result_uncertain", "tool_result_invalid", "tool_progress_incomplete", "answer_citation_required", "interaction_unavailable", "interaction_closed", "interaction_expired", "interaction_access_denied", "question_must_be_separate", "run_plan_failed", "run_plan_incomplete", "run_plan_progress_order", "run_plan_step_missing", "run_progress_order",
		"execution_reference_invalid", "execution_reference_changed", "execution_read_unavailable", "result_reference_invalid", "result_reference_changed", "result_not_found", "result_read_unavailable", "tool_call_not_found", "run_not_found",
		"attachment_access_denied", "attachments_unavailable", "attachment_not_found", "attachment_content_not_found", "attachment_content_mismatch", "message_image_reference_invalid", "message_image_reference_changed", "message_image_source_unavailable", "model_image_input_unsupported",
		"provider_access_denied", "provider_quota_exhausted", "provider_rate_limited", "provider_busy", "provider_timeout", "provider_network", "provider_request_invalid", "provider_unavailable", "provider_failed", "provider_protocol_invalid", "provider_tool_finish_invalid", "provider_tool_call_count_invalid", "provider_tool_name_invalid", "provider_tool_mixed_content", "provider_tool_call_shape_invalid", "provider_tool_arguments_invalid", "provider_tool_required_ignored", "provider_stream_event_invalid", "provider_stream_event_order_invalid", "provider_stream_tool_identity_invalid", "provider_stream_output_invalid", "provider_stream_replay_conflict", "provider_usage_invalid", "provider_output_budget_exceeded", "model_output_truncated", "run_plan_model_invalid", "run_plan_invalid", "run_plan_input_invalid", "run_plan_timeout",
		"model_cancelled", "model_timeout", "model_provider_failed", "model_unavailable", "model_request_invalid", "model_access_denied":
		return true
	default:
		return false
	}
}

func newModelClassifiedError(outcome harness.EffectOutcome, class harness.FailureClass, code string, cause error) error {
	failure, err := harness.NewEffectFailure(class, code)
	if err != nil {
		return errors.Join(ErrModelEffectInvalid, cause, err)
	}
	classified, err := harnessports.NewClassifiedEffectError(outcome, failure, cause)
	if err != nil {
		return errors.Join(ErrModelEffectInvalid, cause, err)
	}
	return classified
}

func cloneModelDescriptor(value agentsdk.ConversationModelDescriptor) agentsdk.ConversationModelDescriptor {
	value.Capabilities.ReasoningEfforts = append([]string(nil), value.Capabilities.ReasoningEfforts...)
	return value
}

func cloneModelControlDescriptor(value ModelControlDescriptor) ModelControlDescriptor {
	value.Model = cloneModelDescriptor(value.Model)
	if value.Price != nil {
		price := *value.Price
		value.Price = &price
	}
	value.BillingPrice = cloneEffectPrice(value.BillingPrice)
	return value
}

func cloneEffectPrice(value *harness.EffectPriceSnapshot) *harness.EffectPriceSnapshot {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func effectPriceMatches(left, right *harness.EffectPriceSnapshot) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func cloneConversationModelResult(value *agentsdk.ConversationModelResult) *agentsdk.ConversationModelResult {
	if value == nil {
		return nil
	}
	copy := *value
	copy.Usage = cloneModelUsage(value.Usage)
	return &copy
}

func cloneConversationStepResult(value *agentsdk.ConversationStepResult) *agentsdk.ConversationStepResult {
	if value == nil {
		return nil
	}
	copy := *value
	copy.Message.ContentBlocks = append([]agentsdk.ConversationContentBlock(nil), value.Message.ContentBlocks...)
	copy.Message.ToolCalls = append([]agentsdk.ConversationToolCall(nil), value.Message.ToolCalls...)
	copy.Message.ProviderState = append(json.RawMessage(nil), value.Message.ProviderState...)
	copy.Usage = cloneModelUsage(value.Usage)
	return &copy
}

func cloneModelUsage(value map[string]any) map[string]any {
	if len(value) == 0 {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var copy map[string]any
	if json.Unmarshal(raw, &copy) != nil {
		return nil
	}
	return copy
}

var _ harnessports.EffectHandler = (*modelEffectHandler)(nil)
