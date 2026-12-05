package agenteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const ModelFixtureVersion = 3

const (
	fixtureCallGenerate = "generate"
	fixtureCallStep     = "step"
)

type modelTokenEstimator interface {
	EstimateConversationInputTokens(agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error)
	EstimateConversationStepInputTokens(agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error)
}

// ModelFixture records every paid model boundary used by the conversation
// runtime, including planning, summary, memory and execution calls. Requests
// are represented by canonical hashes; only provider outputs needed to replay
// the loop are retained. Overlapping calls share a concurrency group. Replay
// preserves strict order between groups while matching calls inside one group
// by their canonical request identity instead of scheduler arrival order.
type ModelFixture struct {
	Version                int                                    `json:"version"`
	ID                     string                                 `json:"id"`
	Identity               agentsdk.ConversationModelIdentity     `json:"identity"`
	Capabilities           agentsdk.ConversationModelCapabilities `json:"capabilities"`
	DefaultReasoningEffort string                                 `json:"default_reasoning_effort"`
	MaxOutputTokens        int                                    `json:"max_output_tokens"`
	Sizes                  []ModelFixtureSize                     `json:"sizes"`
	Calls                  []ModelFixtureCall                     `json:"calls"`
	SHA256                 string                                 `json:"sha256"`
}

type ModelFixtureSize struct {
	RequestSHA256        string `json:"request_sha256"`
	Bytes                int    `json:"bytes"`
	InputTokenUpperBound int    `json:"input_token_upper_bound"`
	ExactTokenizer       bool   `json:"exact_tokenizer"`
}

type ModelFixtureCall struct {
	ConcurrencyGroup int                               `json:"concurrency_group"`
	Kind             string                            `json:"kind"`
	Purpose          string                            `json:"purpose"`
	RequestSHA256    string                            `json:"request_sha256"`
	Events           []agentsdk.ConversationModelEvent `json:"events,omitempty"`
	GenerateResult   *agentsdk.ConversationModelResult `json:"generate_result,omitempty"`
	StepResult       *agentsdk.ConversationStepResult  `json:"step_result,omitempty"`
	Failure          *ModelFixtureFailure              `json:"failure,omitempty"`
}

type ModelFixtureFailure struct {
	ErrorCode              string         `json:"error_code"`
	Retryable              bool           `json:"retryable"`
	RetryAfterMilliseconds int64          `json:"retry_after_ms,omitempty"`
	Usage                  map[string]any `json:"usage,omitempty"`
}

// RecordingModel requires the exact provider sizing and output-limit ports.
// Allowing a fallback here would make replay change compaction decisions and
// would invalidate comparisons even when the visible model output was equal.
type RecordingModel struct {
	base         agentsdk.ConversationModel
	agent        agentsdk.ConversationAgentModel
	capabilities agentsdk.ConversationModelCapabilitiesProvider
	limiter      agentsdk.ConversationModelOutputLimiter
	estimator    modelTokenEstimator

	mu               sync.Mutex
	active           int
	concurrencyGroup int
	calls            []ModelFixtureCall
	sizeOrder        []string
	sizes            map[string]ModelFixtureSize
}

func NewRecordingModel(base agentsdk.ConversationModel) (*RecordingModel, error) {
	if base == nil {
		return nil, fmt.Errorf("recording model requires a base model")
	}
	agent, ok := base.(agentsdk.ConversationAgentModel)
	if !ok {
		return nil, fmt.Errorf("recording model requires conversation execution support")
	}
	capabilities, ok := base.(agentsdk.ConversationModelCapabilitiesProvider)
	if !ok {
		return nil, fmt.Errorf("recording model requires declared capabilities")
	}
	limiter, ok := base.(agentsdk.ConversationModelOutputLimiter)
	if !ok || limiter.ConversationModelMaxOutputTokens() < 1 {
		return nil, fmt.Errorf("recording model requires an output token limit")
	}
	estimator, ok := base.(modelTokenEstimator)
	if !ok {
		return nil, fmt.Errorf("recording model requires pure token estimation")
	}
	identity := agent.ConversationModelIdentity()
	if identity.Provider == "" || identity.Protocol == "" || identity.Model == "" || identity.Fingerprint == "" {
		return nil, fmt.Errorf("recording model identity is incomplete")
	}
	return &RecordingModel{base: base, agent: agent, capabilities: capabilities, limiter: limiter, estimator: estimator, sizes: map[string]ModelFixtureSize{}}, nil
}

func (model *RecordingModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.agent.ConversationModelIdentity()
}

func (model *RecordingModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return model.capabilities.ConversationModelCapabilities()
}

func (model *RecordingModel) ConversationModelDefaultReasoningEffort() string {
	return model.capabilities.ConversationModelDefaultReasoningEffort()
}

func (model *RecordingModel) ConversationModelMaxOutputTokens() int {
	return model.limiter.ConversationModelMaxOutputTokens()
}

func (model *RecordingModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	estimate, err := model.EstimateConversationStepInputTokens(request)
	return estimate.SerializedBytes(), err
}

func (model *RecordingModel) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	digest, err := modelFixtureDigest(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	estimate, err := model.estimator.EstimateConversationInputTokens(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	if !estimate.Valid() {
		return harnessports.TokenEstimate{}, fmt.Errorf("recorded model token estimate is invalid")
	}
	return model.recordTokenEstimate(digest, estimate)
}

func (model *RecordingModel) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	digest, err := modelFixtureDigest(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	estimate, err := model.estimator.EstimateConversationStepInputTokens(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	if !estimate.Valid() {
		return harnessports.TokenEstimate{}, fmt.Errorf("recorded model token estimate is invalid")
	}
	return model.recordTokenEstimate(digest, estimate)
}

func (model *RecordingModel) recordTokenEstimate(digest string, estimate harnessports.TokenEstimate) (harnessports.TokenEstimate, error) {
	record := ModelFixtureSize{RequestSHA256: digest, Bytes: estimate.SerializedBytes(), InputTokenUpperBound: estimate.InputTokenUpperBound(), ExactTokenizer: estimate.ExactTokenizer()}
	model.mu.Lock()
	defer model.mu.Unlock()
	if previous, exists := model.sizes[digest]; exists && previous != record {
		return harnessports.TokenEstimate{}, fmt.Errorf("provider returned inconsistent token estimate")
	} else if !exists {
		model.sizes[digest] = record
		model.sizeOrder = append(model.sizeOrder, digest)
	}
	return estimate, nil
}

func (model *RecordingModel) GenerateConversation(ctx context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	digest, err := modelFixtureDigest(request)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	callIndex := model.begin(fixtureCallGenerate, request.Purpose, digest)
	result, callErr := model.base.GenerateConversation(ctx, request)
	call := ModelFixtureCall{Kind: fixtureCallGenerate, Purpose: request.Purpose, RequestSHA256: digest}
	if callErr == nil {
		copy := result
		call.GenerateResult = &copy
	} else {
		call.Failure = recordedModelFailure(callErr)
	}
	model.finish(callIndex, call)
	return result, callErr
}

func (model *RecordingModel) StreamConversationStep(ctx context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	digest, err := modelFixtureDigest(request)
	if err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	callIndex := model.begin(fixtureCallStep, "execution", digest)
	events := []agentsdk.ConversationModelEvent{}
	result, callErr := model.agent.StreamConversationStep(ctx, request, func(event agentsdk.ConversationModelEvent) error {
		events = append(events, event)
		return emit(event)
	})
	call := ModelFixtureCall{Kind: fixtureCallStep, Purpose: "execution", RequestSHA256: digest, Events: events}
	if callErr == nil {
		copy := result
		call.StepResult = &copy
	} else {
		call.Failure = recordedModelFailure(callErr)
	}
	model.finish(callIndex, call)
	return result, callErr
}

func (model *RecordingModel) begin(kind, purpose, digest string) int {
	model.mu.Lock()
	defer model.mu.Unlock()
	if model.active == 0 {
		model.concurrencyGroup++
	}
	model.active++
	index := len(model.calls)
	model.calls = append(model.calls, ModelFixtureCall{ConcurrencyGroup: model.concurrencyGroup, Kind: kind, Purpose: purpose, RequestSHA256: digest})
	return index
}

func (model *RecordingModel) finish(index int, call ModelFixtureCall) {
	model.mu.Lock()
	defer model.mu.Unlock()
	call.ConcurrencyGroup = model.calls[index].ConcurrencyGroup
	model.calls[index] = call
	model.active--
}

func (model *RecordingModel) Fixture(id string) (ModelFixture, error) {
	model.mu.Lock()
	defer model.mu.Unlock()
	if model.active != 0 {
		return ModelFixture{}, fmt.Errorf("cannot freeze an active model fixture")
	}
	if len(model.calls) == 0 {
		return ModelFixture{}, fmt.Errorf("cannot freeze an empty model fixture")
	}
	fixture := ModelFixture{
		Version: ModelFixtureVersion, ID: id, Identity: model.agent.ConversationModelIdentity(), Capabilities: model.capabilities.ConversationModelCapabilities(),
		DefaultReasoningEffort: model.capabilities.ConversationModelDefaultReasoningEffort(), MaxOutputTokens: model.limiter.ConversationModelMaxOutputTokens(),
		Calls: append([]ModelFixtureCall(nil), model.calls...), Sizes: make([]ModelFixtureSize, 0, len(model.sizeOrder)),
	}
	for _, digest := range model.sizeOrder {
		fixture.Sizes = append(fixture.Sizes, model.sizes[digest])
	}
	return sealModelFixture(fixture)
}

type ReplayModel struct {
	fixture  ModelFixture
	sizes    map[string]ModelFixtureSize
	mu       sync.Mutex
	cursor   int
	consumed []bool
}

func NewReplayModel(fixture ModelFixture) (*ReplayModel, error) {
	if err := validateModelFixture(fixture); err != nil {
		return nil, err
	}
	fixture, err := cloneModelFixture(fixture)
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]ModelFixtureSize, len(fixture.Sizes))
	for _, size := range fixture.Sizes {
		sizes[size.RequestSHA256] = size
	}
	return &ReplayModel{fixture: fixture, sizes: sizes, consumed: make([]bool, len(fixture.Calls))}, nil
}

func (model *ReplayModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.fixture.Identity
}

func (model *ReplayModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return model.fixture.Capabilities
}

func (model *ReplayModel) ConversationModelDefaultReasoningEffort() string {
	return model.fixture.DefaultReasoningEffort
}

func (model *ReplayModel) ConversationModelMaxOutputTokens() int {
	return model.fixture.MaxOutputTokens
}

func (model *ReplayModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	estimate, err := model.EstimateConversationStepInputTokens(request)
	return estimate.SerializedBytes(), err
}

func (model *ReplayModel) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return model.replayTokenEstimate(request)
}

func (model *ReplayModel) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return model.replayTokenEstimate(request)
}

func (model *ReplayModel) replayTokenEstimate(request any) (harnessports.TokenEstimate, error) {
	digest, err := modelFixtureDigest(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	size, exists := model.sizes[digest]
	if !exists {
		return harnessports.TokenEstimate{}, fmt.Errorf("model fixture has no recorded token estimate for request %s", digest)
	}
	return harnessports.NewTokenEstimate(size.Bytes, size.InputTokenUpperBound, size.ExactTokenizer)
}

func (model *ReplayModel) GenerateConversation(_ context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	digest, err := modelFixtureDigest(request)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	call, err := model.next(fixtureCallGenerate, request.Purpose, digest)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	if call.Failure != nil {
		return agentsdk.ConversationModelResult{}, &replayModelFailure{failure: *call.Failure}
	}
	return *call.GenerateResult, nil
}

func (model *ReplayModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	digest, err := modelFixtureDigest(request)
	if err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	call, err := model.next(fixtureCallStep, "execution", digest)
	if err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	for _, event := range call.Events {
		if err = emit(event); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
	}
	if call.Failure != nil {
		return agentsdk.ConversationStepResult{}, &replayModelFailure{failure: *call.Failure}
	}
	return *call.StepResult, nil
}

func (model *ReplayModel) next(kind, purpose, digest string) (ModelFixtureCall, error) {
	model.mu.Lock()
	defer model.mu.Unlock()
	if model.cursor >= len(model.fixture.Calls) {
		return ModelFixtureCall{}, fmt.Errorf("model fixture received an unrecorded %s call", kind)
	}
	group := model.fixture.Calls[model.cursor].ConcurrencyGroup
	for index := model.cursor; index < len(model.fixture.Calls) && model.fixture.Calls[index].ConcurrencyGroup == group; index++ {
		call := model.fixture.Calls[index]
		if model.consumed[index] || call.Kind != kind || call.Purpose != purpose || call.RequestSHA256 != digest {
			continue
		}
		model.consumed[index] = true
		for model.cursor < len(model.fixture.Calls) && model.consumed[model.cursor] {
			model.cursor++
		}
		return call, nil
	}
	call := model.fixture.Calls[model.cursor]
	return ModelFixtureCall{}, fmt.Errorf("model fixture concurrency group %d does not match: got %s/%s/%s, next recorded call is %s/%s/%s", group, kind, purpose, digest, call.Kind, call.Purpose, call.RequestSHA256)
}

func (model *ReplayModel) AssertConsumed() error {
	model.mu.Lock()
	defer model.mu.Unlock()
	if model.cursor != len(model.fixture.Calls) {
		return fmt.Errorf("model fixture consumed %d of %d calls", model.cursor, len(model.fixture.Calls))
	}
	return nil
}

type replayModelFailure struct{ failure ModelFixtureFailure }

func (failure *replayModelFailure) Error() string {
	return "recorded model failure: " + failure.failure.ErrorCode
}

func (failure *replayModelFailure) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return agentsdk.ConversationModelFailureDetails{
		Retryable: failure.failure.Retryable, RetryAfter: time.Duration(failure.failure.RetryAfterMilliseconds) * time.Millisecond,
		Usage: cloneFixtureMap(failure.failure.Usage), ErrorCode: failure.failure.ErrorCode,
	}
}

func recordedModelFailure(err error) *ModelFixtureFailure {
	details := agentsdk.ConversationModelFailureDetails{ErrorCode: "model_error"}
	var provider agentsdk.ConversationModelFailureProvider
	if errors.As(err, &provider) {
		details = provider.ConversationModelFailureDetails()
	}
	if details.ErrorCode == "" {
		details.ErrorCode = "model_error"
	}
	return &ModelFixtureFailure{ErrorCode: details.ErrorCode, Retryable: details.Retryable, RetryAfterMilliseconds: details.RetryAfter.Milliseconds(), Usage: cloneFixtureMap(details.Usage)}
}

func cloneModelFixture(fixture ModelFixture) (ModelFixture, error) {
	raw, err := json.Marshal(fixture)
	if err != nil {
		return ModelFixture{}, fmt.Errorf("clone model fixture: %w", err)
	}
	var clone ModelFixture
	if err = json.Unmarshal(raw, &clone); err != nil {
		return ModelFixture{}, fmt.Errorf("clone model fixture: %w", err)
	}
	return clone, nil
}

func sealModelFixture(fixture ModelFixture) (ModelFixture, error) {
	fixture.ID = strings.TrimSpace(fixture.ID)
	fixture.SHA256 = ""
	if fixture.ID == "" {
		return ModelFixture{}, fmt.Errorf("model fixture ID is required")
	}
	var err error
	fixture, err = cloneModelFixture(fixture)
	if err != nil {
		return ModelFixture{}, err
	}
	digest, err := modelFixtureDigest(fixture)
	if err != nil {
		return ModelFixture{}, err
	}
	fixture.SHA256 = digest
	if err = validateModelFixture(fixture); err != nil {
		return ModelFixture{}, err
	}
	return fixture, nil
}

func validateModelFixture(fixture ModelFixture) error {
	if fixture.Version != ModelFixtureVersion || strings.TrimSpace(fixture.ID) == "" || fixture.Identity.Provider == "" || fixture.Identity.Protocol == "" || fixture.Identity.Model == "" || fixture.Identity.Fingerprint == "" || fixture.MaxOutputTokens < 1 || len(fixture.Calls) == 0 || !validSHA256(fixture.SHA256) {
		return fmt.Errorf("model fixture identity is invalid")
	}
	want := fixture.SHA256
	fixture.SHA256 = ""
	digest, err := modelFixtureDigest(fixture)
	if err != nil || digest != want {
		return fmt.Errorf("model fixture hash is invalid")
	}
	seenSizes := map[string]bool{}
	for _, size := range fixture.Sizes {
		if !validSHA256(size.RequestSHA256) || size.Bytes < 1 || size.InputTokenUpperBound < 1 || seenSizes[size.RequestSHA256] {
			return fmt.Errorf("model fixture input size is invalid")
		}
		seenSizes[size.RequestSHA256] = true
	}
	lastGroup := 0
	seenInGroup := map[string]bool{}
	for index, call := range fixture.Calls {
		if call.ConcurrencyGroup < 1 || call.ConcurrencyGroup < lastGroup || call.ConcurrencyGroup > lastGroup+1 {
			return fmt.Errorf("model fixture call %d has invalid concurrency group", index)
		}
		if call.ConcurrencyGroup != lastGroup {
			lastGroup = call.ConcurrencyGroup
			seenInGroup = map[string]bool{}
		}
		identity := call.Kind + "\x00" + call.Purpose + "\x00" + call.RequestSHA256
		if seenInGroup[identity] {
			return fmt.Errorf("model fixture call %d is ambiguous within concurrency group %d", index, call.ConcurrencyGroup)
		}
		seenInGroup[identity] = true
		generate := call.Kind == fixtureCallGenerate && call.GenerateResult != nil && call.StepResult == nil && call.Failure == nil
		step := call.Kind == fixtureCallStep && call.StepResult != nil && call.GenerateResult == nil && call.Failure == nil
		failed := call.Failure != nil && call.GenerateResult == nil && call.StepResult == nil && call.Failure.ErrorCode != "" && call.Failure.RetryAfterMilliseconds >= 0
		if !validSHA256(call.RequestSHA256) || call.Purpose == "" || !(generate || step || failed) {
			return fmt.Errorf("model fixture call %d is invalid", index)
		}
		if call.Kind == fixtureCallGenerate && len(call.Events) != 0 || call.Kind == fixtureCallStep && call.Purpose != "execution" {
			return fmt.Errorf("model fixture call %d has invalid stream data", index)
		}
	}
	return nil
}

func modelFixtureDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("model fixture value is not serializable: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func cloneFixtureMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = cloneFixtureValue(item)
	}
	return out
}

func cloneFixtureValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneFixtureMap(typed)
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = cloneFixtureValue(item)
		}
		return out
	default:
		// JSON scalar values and immutable application scalars are value types.
		return typed
	}
}
