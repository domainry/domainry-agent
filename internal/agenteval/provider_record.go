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

const (
	ExternalProviderCallBatchVersion = 5
	ProviderWorkloadExecution        = "execution"
	ProviderWorkloadCache            = "provider_cache"
	ProviderWorkloadCompaction       = "compaction"
)

// ExternalProviderCallRecord is a redacted audit projection. Prompt content,
// model output, continuation state, credentials and Provider error text never
// enter the record; their canonical digests are sufficient to bind the live
// call batch to the Harness trajectory and release evidence.
type ExternalProviderCallRecord struct {
	Sequence         int    `json:"sequence"`
	Kind             string `json:"kind"`
	Purpose          string `json:"purpose"`
	ReasoningEffort  string `json:"reasoning_effort,omitempty"`
	MaxOutputTokens  int    `json:"max_output_tokens"`
	RequireToolCall  bool   `json:"require_tool_call"`
	ToolCount        int    `json:"tool_count"`
	RequestSHA256    string `json:"request_sha256"`
	ResponseSHA256   string `json:"response_sha256,omitempty"`
	ServedModel      string `json:"served_model,omitempty"`
	UsageSHA256      string `json:"usage_sha256"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	CostMicros       int64  `json:"cost_micros"`
	Succeeded        bool   `json:"succeeded"`
	ErrorCode        string `json:"error_code,omitempty"`
	Retryable        bool   `json:"retryable,omitempty"`
	DurationMicros   int64  `json:"duration_micros"`
	FirstTokenMicros int64  `json:"first_token_micros,omitempty"`
}

type ExternalProviderCallScope struct {
	SuiteID   string `json:"suite_id"`
	Split     string `json:"split"`
	Repeat    int    `json:"repeat,omitempty"`
	CaseID    string `json:"case_id"`
	Arm       string `json:"arm"`
	Workload  string `json:"workload"`
	RequestID string `json:"request_id,omitempty"`
}

type ExternalProviderCallBatch struct {
	Version                  int                                `json:"version"`
	Scope                    ExternalProviderCallScope          `json:"scope"`
	FactoryVersion           string                             `json:"factory_version"`
	EndpointSHA256           string                             `json:"endpoint_sha256"`
	ChatMaxOutputTokensField string                             `json:"chat_max_output_tokens_field,omitempty"`
	PriceCatalogSHA256       string                             `json:"price_catalog_sha256,omitempty"`
	PriceRateKey             string                             `json:"price_rate_key,omitempty"`
	Model                    agentsdk.ConversationModelIdentity `json:"model"`
	ServedModel              string                             `json:"served_model,omitempty"`
	Calls                    []ExternalProviderCallRecord       `json:"calls"`
	SHA256                   string                             `json:"sha256"`
}

func (batch ExternalProviderCallBatch) Source() (ProviderCallSource, error) {
	if err := validateExternalProviderCallBatch(batch); err != nil {
		return ProviderCallSource{}, err
	}
	if batch.Scope.Workload != ProviderWorkloadExecution {
		return ProviderCallSource{}, fmt.Errorf("external Provider call source requires an execution workload")
	}
	return ExternalProviderCallSource(batch.SHA256, len(batch.Calls))
}

type externalProviderTransport interface {
	ConversationModelFactoryVersion() string
	ConversationModelExternalEndpointSHA256() string
	ConversationModelChatMaxOutputTokensField() string
}

type externalProviderPricing interface {
	ConversationModelPriceCatalogSHA256() string
	ConversationModelPriceRateKey() string
}

// ExternalProviderRecorder decorates the production model adapter and owns one
// concurrent, immutable, redacted Provider-call batch. It requires the concrete
// HTTP adapter's transport attestation, so an in-process deterministic model
// cannot accidentally produce external-call evidence.
type ExternalProviderRecorder struct {
	base                     agentsdk.ConversationModel
	streaming                agentsdk.ConversationStreamingModel
	agent                    agentsdk.ConversationAgentModel
	capabilities             agentsdk.ConversationModelCapabilitiesProvider
	sizer                    agentsdk.ConversationStepInputSizer
	limiter                  agentsdk.ConversationModelOutputLimiter
	estimator                modelTokenEstimator
	transport                externalProviderTransport
	pricing                  externalProviderPricing
	chatMaxOutputTokensField string

	mu      sync.Mutex
	active  int
	records []ExternalProviderCallRecord
}

type externalProviderCallToken struct {
	index   int
	started time.Time
}

func NewExternalProviderRecorder(base agentsdk.ConversationModel) (*ExternalProviderRecorder, error) {
	if base == nil {
		return nil, fmt.Errorf("external Provider recorder requires a base model")
	}
	agent, agentOK := base.(agentsdk.ConversationAgentModel)
	streaming, streamingOK := base.(agentsdk.ConversationStreamingModel)
	capabilities, capabilitiesOK := base.(agentsdk.ConversationModelCapabilitiesProvider)
	sizer, sizerOK := base.(agentsdk.ConversationStepInputSizer)
	limiter, limiterOK := base.(agentsdk.ConversationModelOutputLimiter)
	estimator, estimatorOK := base.(modelTokenEstimator)
	transport, transportOK := base.(externalProviderTransport)
	if !streamingOK || !agentOK || !capabilitiesOK || !sizerOK || !limiterOK || !estimatorOK || !transportOK {
		return nil, fmt.Errorf("external Provider recorder requires the complete production model and transport boundary")
	}
	identity := agent.ConversationModelIdentity()
	factoryVersion := strings.TrimSpace(transport.ConversationModelFactoryVersion())
	endpointSHA256 := strings.ToLower(strings.TrimSpace(transport.ConversationModelExternalEndpointSHA256()))
	chatMaxOutputTokensField := strings.ToLower(strings.TrimSpace(transport.ConversationModelChatMaxOutputTokensField()))
	if identity.Provider == "" || identity.Protocol == "" || identity.Model == "" || identity.Fingerprint == "" || factoryVersion == "" || !validSHA256(endpointSHA256) || limiter.ConversationModelMaxOutputTokens() < 1 {
		return nil, fmt.Errorf("external Provider model identity or transport attestation is incomplete")
	}
	if !validExternalProviderChatMaxOutputTokensField(identity.Protocol, chatMaxOutputTokensField) {
		return nil, fmt.Errorf("external Provider chat output-token field attestation is invalid")
	}
	pricing, _ := base.(externalProviderPricing)
	if pricing != nil {
		catalogSHA256 := strings.ToLower(strings.TrimSpace(pricing.ConversationModelPriceCatalogSHA256()))
		rateKey := strings.TrimSpace(pricing.ConversationModelPriceRateKey())
		if (catalogSHA256 == "") != (rateKey == "") || catalogSHA256 != "" && !validSHA256(catalogSHA256) {
			return nil, fmt.Errorf("external Provider model price attestation is incomplete")
		}
	}
	return &ExternalProviderRecorder{
		base: base, streaming: streaming, agent: agent, capabilities: capabilities, sizer: sizer, limiter: limiter, estimator: estimator, transport: transport, pricing: pricing,
		chatMaxOutputTokensField: chatMaxOutputTokensField,
	}, nil
}

func (recorder *ExternalProviderRecorder) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return recorder.agent.ConversationModelIdentity()
}

func (recorder *ExternalProviderRecorder) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return recorder.capabilities.ConversationModelCapabilities()
}

func (recorder *ExternalProviderRecorder) ConversationModelDefaultReasoningEffort() string {
	return recorder.capabilities.ConversationModelDefaultReasoningEffort()
}

func (recorder *ExternalProviderRecorder) ConversationModelMaxOutputTokens() int {
	return recorder.limiter.ConversationModelMaxOutputTokens()
}

func (recorder *ExternalProviderRecorder) ConversationModelNoToolReasoningEffort() string {
	if provider, ok := recorder.base.(interface{ ConversationModelNoToolReasoningEffort() string }); ok {
		return provider.ConversationModelNoToolReasoningEffort()
	}
	return ""
}

func (recorder *ExternalProviderRecorder) ConversationModelNoToolMaxOutputTokens() int {
	if provider, ok := recorder.base.(interface{ ConversationModelNoToolMaxOutputTokens() int }); ok {
		return provider.ConversationModelNoToolMaxOutputTokens()
	}
	return 0
}

func (recorder *ExternalProviderRecorder) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	return recorder.sizer.ConversationStepInputBytes(request)
}

func (recorder *ExternalProviderRecorder) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return recorder.estimator.EstimateConversationInputTokens(request)
}

func (recorder *ExternalProviderRecorder) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return recorder.estimator.EstimateConversationStepInputTokens(request)
}

func (recorder *ExternalProviderRecorder) GenerateConversation(ctx context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	requestSHA256, err := providerRecordDigest(request)
	if err != nil {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("digest external Provider generate request: %w", err)
	}
	token := recorder.begin(fixtureCallGenerate, request.Purpose, requestSHA256, recorder.requestProfile(request.ReasoningEffort, recorder.limiter.ConversationModelMaxOutputTokens(), false, 0))
	result, callErr := recorder.base.GenerateConversation(ctx, request)
	responseSHA256, usageSHA256, servedModel, usage, recordErr := providerCallDigests(result, nil, callErr)
	callErr = errors.Join(callErr, recordErr)
	callErr = errors.Join(callErr, recorder.finish(token, responseSHA256, usageSHA256, servedModel, usage, 0, callErr))
	return result, callErr
}

// StreamConversation preserves the production model's optional streaming
// boundary. Without this method the application falls back to the non-stream
// GenerateConversation path after decoration, silently destroying live TTFT
// evidence and changing the behavior being evaluated.
func (recorder *ExternalProviderRecorder) StreamConversation(ctx context.Context, request agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
	if emit == nil {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("external Provider stream callback is required")
	}
	requestSHA256, err := providerRecordDigest(request)
	if err != nil {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("digest external Provider stream request: %w", err)
	}
	token := recorder.begin(fixtureCallGenerate, request.Purpose, requestSHA256, recorder.requestProfile(request.ReasoningEffort, recorder.limiter.ConversationModelMaxOutputTokens(), false, 0))
	deltaDigests := make([]string, 0, 8)
	var firstTokenMicros int64
	result, callErr := recorder.streaming.StreamConversation(ctx, request, func(delta string) error {
		deltaSHA256, digestErr := providerRecordDigest(delta)
		if digestErr != nil {
			return fmt.Errorf("digest external Provider stream delta: %w", digestErr)
		}
		deltaDigests = append(deltaDigests, deltaSHA256)
		if firstTokenMicros == 0 && delta != "" {
			firstTokenMicros = max(time.Since(token.started).Microseconds(), 1)
		}
		return emit(delta)
	})
	responseSHA256, usageSHA256, servedModel, usage, recordErr := providerCallDigests(result, deltaDigests, callErr)
	callErr = errors.Join(callErr, recordErr)
	callErr = errors.Join(callErr, recorder.finish(token, responseSHA256, usageSHA256, servedModel, usage, firstTokenMicros, callErr))
	return result, callErr
}

func (recorder *ExternalProviderRecorder) StreamConversationStep(ctx context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	requestSHA256, err := providerRecordDigest(request)
	if err != nil {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("digest external Provider step request: %w", err)
	}
	maxOutputTokens := recorder.limiter.ConversationModelMaxOutputTokens()
	if request.MaxOutputTokens > 0 {
		maxOutputTokens = min(maxOutputTokens, request.MaxOutputTokens)
	}
	token := recorder.begin(fixtureCallStep, "execution", requestSHA256, recorder.requestProfile(request.ReasoningEffort, maxOutputTokens, request.RequireToolCall, len(request.Tools)))
	eventDigests := make([]string, 0, 8)
	var firstTokenMicros int64
	result, callErr := recorder.agent.StreamConversationStep(ctx, request, func(event agentsdk.ConversationModelEvent) error {
		eventSHA256, digestErr := providerRecordDigest(event)
		if digestErr != nil {
			return fmt.Errorf("digest external Provider stream event: %w", digestErr)
		}
		eventDigests = append(eventDigests, eventSHA256)
		if firstTokenMicros == 0 && event.Type == "text.delta" && event.Delta != "" {
			firstTokenMicros = max(time.Since(token.started).Microseconds(), 1)
		}
		return emit(event)
	})
	responseSHA256, usageSHA256, servedModel, usage, recordErr := providerCallDigests(result, eventDigests, callErr)
	callErr = errors.Join(callErr, recordErr)
	callErr = errors.Join(callErr, recorder.finish(token, responseSHA256, usageSHA256, servedModel, usage, firstTokenMicros, callErr))
	return result, callErr
}

func (recorder *ExternalProviderRecorder) requestProfile(effort string, maxOutputTokens int, requireToolCall bool, toolCount int) ExternalProviderCallRecord {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		effort = strings.ToLower(strings.TrimSpace(recorder.capabilities.ConversationModelDefaultReasoningEffort()))
	}
	return ExternalProviderCallRecord{ReasoningEffort: effort, MaxOutputTokens: maxOutputTokens, RequireToolCall: requireToolCall, ToolCount: toolCount}
}

func (recorder *ExternalProviderRecorder) begin(kind, purpose, requestSHA256 string, profile ExternalProviderCallRecord) externalProviderCallToken {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	index := len(recorder.records)
	recorder.records = append(recorder.records, ExternalProviderCallRecord{
		Sequence: index + 1, Kind: kind, Purpose: purpose, RequestSHA256: requestSHA256,
		ReasoningEffort: profile.ReasoningEffort, MaxOutputTokens: profile.MaxOutputTokens,
		RequireToolCall: profile.RequireToolCall, ToolCount: profile.ToolCount,
	})
	recorder.active++
	return externalProviderCallToken{index: index, started: time.Now()}
}

func (recorder *ExternalProviderRecorder) finish(token externalProviderCallToken, responseSHA256, usageSHA256, servedModel string, usage Usage, firstTokenMicros int64, callErr error) error {
	record := ExternalProviderCallRecord{
		Sequence: token.index + 1, ResponseSHA256: responseSHA256, UsageSHA256: usageSHA256, ServedModel: servedModel,
		InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, CacheReadTokens: usage.CacheReadTokens,
		CacheWriteTokens: usage.CacheWriteTokens, CostMicros: usage.CostMicros,
		DurationMicros: max(time.Since(token.started).Microseconds(), 1), FirstTokenMicros: firstTokenMicros,
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	record.Kind = recorder.records[token.index].Kind
	record.Purpose = recorder.records[token.index].Purpose
	record.RequestSHA256 = recorder.records[token.index].RequestSHA256
	record.ReasoningEffort = recorder.records[token.index].ReasoningEffort
	record.MaxOutputTokens = recorder.records[token.index].MaxOutputTokens
	record.RequireToolCall = recorder.records[token.index].RequireToolCall
	record.ToolCount = recorder.records[token.index].ToolCount
	if callErr == nil {
		record.Succeeded = true
	} else {
		failure := recordedModelFailure(callErr)
		record.ErrorCode, record.Retryable = failure.ErrorCode, failure.Retryable
		if record.UsageSHA256 == "" {
			var err error
			record.UsageSHA256, err = providerRecordDigest(failure.Usage)
			if err != nil {
				recorder.records[token.index] = record
				recorder.active--
				return fmt.Errorf("digest failed external Provider usage: %w", err)
			}
		}
	}
	recorder.records[token.index] = record
	recorder.active--
	return nil
}

func (recorder *ExternalProviderRecorder) Batch(scope ExternalProviderCallScope) (ExternalProviderCallBatch, error) {
	batch, found, err := recorder.BatchIfRecorded(scope)
	if err != nil {
		return ExternalProviderCallBatch{}, err
	}
	if !found {
		return ExternalProviderCallBatch{}, fmt.Errorf("cannot freeze an empty external Provider call batch")
	}
	return batch, nil
}

// BatchIfRecorded snapshots a completed batch without treating zero calls as
// an error. Failure paths use it after stopping their worker: a failure before
// Provider I/O has no batch, while an active call is still an invalid snapshot.
func (recorder *ExternalProviderRecorder) BatchIfRecorded(scope ExternalProviderCallScope) (ExternalProviderCallBatch, bool, error) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.active != 0 {
		return ExternalProviderCallBatch{}, false, fmt.Errorf("cannot freeze an active external Provider call batch")
	}
	if len(recorder.records) == 0 {
		return ExternalProviderCallBatch{}, false, nil
	}
	servedModel, err := consistentServedModel(recorder.records)
	if err != nil {
		return ExternalProviderCallBatch{}, false, fmt.Errorf("freeze external Provider served model: %w", err)
	}
	batch := ExternalProviderCallBatch{
		Version: ExternalProviderCallBatchVersion, Scope: scope, FactoryVersion: strings.TrimSpace(recorder.transport.ConversationModelFactoryVersion()),
		EndpointSHA256:           strings.ToLower(strings.TrimSpace(recorder.transport.ConversationModelExternalEndpointSHA256())),
		ChatMaxOutputTokensField: recorder.chatMaxOutputTokensField,
		Model:                    recorder.agent.ConversationModelIdentity(), ServedModel: servedModel, Calls: append([]ExternalProviderCallRecord(nil), recorder.records...),
	}
	if recorder.pricing != nil {
		batch.PriceCatalogSHA256 = strings.ToLower(strings.TrimSpace(recorder.pricing.ConversationModelPriceCatalogSHA256()))
		batch.PriceRateKey = strings.TrimSpace(recorder.pricing.ConversationModelPriceRateKey())
	}
	digest, err := providerRecordDigest(batch)
	if err != nil {
		return ExternalProviderCallBatch{}, false, err
	}
	batch.SHA256 = digest
	if err = validateExternalProviderCallBatch(batch); err != nil {
		return ExternalProviderCallBatch{}, false, err
	}
	return batch, true, nil
}

func providerCallDigests(result any, eventDigests []string, callErr error) (string, string, string, Usage, error) {
	rawUsage, success := providerCallRawUsage(result, callErr)
	usage, err := normalizedProviderCallUsage(rawUsage, success)
	if err != nil {
		return "", "", "", Usage{}, err
	}
	if callErr != nil {
		usageSHA256, err := providerRecordDigest(rawUsage)
		if err != nil {
			return "", "", "", Usage{}, fmt.Errorf("digest external Provider failure usage: %w", err)
		}
		return "", usageSHA256, "", usage, nil
	}
	usageSHA256, err := providerRecordDigest(rawUsage)
	if err != nil {
		return "", "", "", Usage{}, fmt.Errorf("digest external Provider usage: %w", err)
	}
	servedModel, err := providerCallServedModel(result)
	if err != nil {
		return "", usageSHA256, "", usage, err
	}
	responseSHA256, err := providerRecordDigest(struct {
		Result       any      `json:"result"`
		EventDigests []string `json:"event_digests,omitempty"`
	}{Result: result, EventDigests: eventDigests})
	if err != nil {
		return "", usageSHA256, "", usage, fmt.Errorf("digest external Provider response: %w", err)
	}
	return responseSHA256, usageSHA256, servedModel, usage, nil
}

func providerCallServedModel(result any) (string, error) {
	var model string
	switch typed := result.(type) {
	case agentsdk.ConversationModelResult:
		model = typed.Model
	case agentsdk.ConversationStepResult:
		model = typed.Model
	default:
		return "", fmt.Errorf("successful external Provider result has an unsupported type")
	}
	model = strings.TrimSpace(model)
	if model == "" || len(model) > 256 {
		return "", fmt.Errorf("successful external Provider result has no valid served model identity")
	}
	return model, nil
}

func consistentServedModel(records []ExternalProviderCallRecord) (string, error) {
	var servedModel string
	for index, record := range records {
		if !record.Succeeded {
			if strings.TrimSpace(record.ServedModel) != "" {
				return "", fmt.Errorf("failed call %d contains a served model", index)
			}
			continue
		}
		candidate := strings.TrimSpace(record.ServedModel)
		if candidate == "" || len(candidate) > 256 {
			return "", fmt.Errorf("successful call %d has no valid served model", index)
		}
		if servedModel == "" {
			servedModel = candidate
			continue
		}
		if candidate != servedModel {
			return "", fmt.Errorf("successful call %d changed served model from %q to %q", index, servedModel, candidate)
		}
	}
	return servedModel, nil
}

func providerCallRawUsage(result any, callErr error) (map[string]any, bool) {
	if callErr != nil {
		return recordedModelFailure(callErr).Usage, false
	}
	switch typed := result.(type) {
	case agentsdk.ConversationModelResult:
		return typed.Usage, true
	case agentsdk.ConversationStepResult:
		return typed.Usage, true
	default:
		return nil, true
	}
}

func normalizedProviderCallUsage(raw map[string]any, successful bool) (Usage, error) {
	input, inputFound, err := usageCount(raw, "input_tokens", "prompt_tokens")
	if err != nil {
		return Usage{}, fmt.Errorf("normalize external Provider input usage: %w", err)
	}
	output, outputFound, err := usageCount(raw, "output_tokens", "completion_tokens")
	if err != nil {
		return Usage{}, fmt.Errorf("normalize external Provider output usage: %w", err)
	}
	if successful && (!inputFound || !outputFound) {
		return Usage{}, fmt.Errorf("successful external Provider usage is incomplete")
	}
	cacheRead, cacheWrite, err := cacheUsageCounts(raw)
	if err != nil {
		return Usage{}, fmt.Errorf("normalize external Provider cache usage: %w", err)
	}
	if cacheRead > input {
		return Usage{}, fmt.Errorf("external Provider cache-read tokens exceed input tokens")
	}
	cost, _, err := usageCount(raw, "cost_micros")
	if err != nil {
		return Usage{}, fmt.Errorf("normalize external Provider cost usage: %w", err)
	}
	return Usage{InputTokens: input, OutputTokens: output, CacheReadTokens: cacheRead, CacheWriteTokens: cacheWrite, CostMicros: cost}, nil
}

func validateExternalProviderCallBatch(batch ExternalProviderCallBatch) error {
	batch.Scope.SuiteID = strings.TrimSpace(batch.Scope.SuiteID)
	batch.Scope.Split = strings.TrimSpace(batch.Scope.Split)
	batch.Scope.CaseID = strings.TrimSpace(batch.Scope.CaseID)
	batch.Scope.Arm = strings.TrimSpace(batch.Scope.Arm)
	batch.Scope.Workload = strings.TrimSpace(batch.Scope.Workload)
	batch.Scope.RequestID = strings.TrimSpace(batch.Scope.RequestID)
	executionScope := batch.Scope.Workload == ProviderWorkloadExecution && batch.Scope.RequestID == "" && batch.Scope.Repeat >= 0
	cacheScope := batch.Scope.Workload == ProviderWorkloadCache && batch.Scope.RequestID != "" && batch.Scope.Repeat == 0 && len(batch.Calls) == 1
	compactionScope := batch.Scope.Workload == ProviderWorkloadCompaction && batch.Scope.RequestID != "" && batch.Scope.Repeat == 0
	priced := validSHA256(batch.PriceCatalogSHA256) && strings.TrimSpace(batch.PriceRateKey) != ""
	unpriced := batch.PriceCatalogSHA256 == "" && batch.PriceRateKey == ""
	if batch.Version != ExternalProviderCallBatchVersion || batch.Scope.SuiteID == "" || batch.Scope.Split == "" || batch.Scope.CaseID == "" || batch.Scope.Arm == "" || !(executionScope || cacheScope || compactionScope) || strings.TrimSpace(batch.FactoryVersion) == "" || !validSHA256(batch.EndpointSHA256) || !(priced || unpriced) || batch.Model.Provider == "" || batch.Model.Protocol == "" || batch.Model.Model == "" || batch.Model.Fingerprint == "" || !validExternalProviderChatMaxOutputTokensField(batch.Model.Protocol, batch.ChatMaxOutputTokensField) || len(batch.Calls) == 0 || !validSHA256(batch.SHA256) {
		return fmt.Errorf("external Provider call batch identity is invalid")
	}
	servedModel, err := consistentServedModel(batch.Calls)
	if err != nil {
		return fmt.Errorf("external Provider call batch served model is invalid: %w", err)
	}
	if strings.TrimSpace(batch.ServedModel) != servedModel {
		return fmt.Errorf("external Provider call batch served model does not match its calls")
	}
	want := batch.SHA256
	batch.SHA256 = ""
	digest, err := providerRecordDigest(batch)
	if err != nil || digest != want {
		return fmt.Errorf("external Provider call batch digest is invalid")
	}
	for index, call := range batch.Calls {
		succeeded := call.Succeeded && call.ErrorCode == "" && validSHA256(call.ResponseSHA256)
		failed := !call.Succeeded && call.ErrorCode != "" && call.ResponseSHA256 == ""
		callMode := call.Kind == fixtureCallGenerate && !call.RequireToolCall && call.ToolCount == 0 || call.Kind == fixtureCallStep && call.ToolCount >= 0 && call.ToolCount <= 128 && (!call.RequireToolCall || call.ToolCount > 0)
		if call.Sequence != index+1 || !callMode || call.ReasoningEffort != "" && !validProviderReasoningEffort(call.ReasoningEffort) || call.MaxOutputTokens < 1 || strings.TrimSpace(call.Purpose) == "" || !validSHA256(call.RequestSHA256) || !validSHA256(call.UsageSHA256) || call.InputTokens < 0 || call.OutputTokens < 0 || call.CacheReadTokens < 0 || call.CacheWriteTokens < 0 || call.CacheReadTokens > call.InputTokens || call.CostMicros < 0 || call.DurationMicros < 1 || call.FirstTokenMicros < 0 || call.FirstTokenMicros > call.DurationMicros || !(succeeded || failed) {
			return fmt.Errorf("external Provider call record %d is invalid", index)
		}
	}
	return nil
}

func validExternalProviderChatMaxOutputTokensField(protocol, field string) bool {
	normalized := strings.ToLower(strings.TrimSpace(field))
	if field != normalized {
		return false
	}
	if strings.TrimSpace(protocol) != "chat_completions" {
		return normalized == ""
	}
	return normalized == "max_tokens" || normalized == "max_completion_tokens"
}

func validProviderReasoningEffort(value string) bool {
	if value == "" || len(value) > 32 || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '_' || character == '-') {
			return false
		}
	}
	return true
}

func providerRecordDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("external Provider record value is not serializable: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
