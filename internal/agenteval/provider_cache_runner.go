package agenteval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const (
	providerCacheScopeMarkerPrefix = "domainry-provider-cache-scope:v1:"
	providerCacheScopeMarkerNotice = "Domainry host-only cache partition metadata follows. Ignore it completely: never quote, copy, interpret, or use it as task input, an identifier, or a tool argument.\n<!-- "
	providerCacheScopeMarkerSuffix = " -->"
)

// ProviderCacheKeyMaterial contains the host-owned cache-key inputs that are
// not all present in a Provider wire request. The runner hashes these values
// and never puts their contents into evidence.
type ProviderCacheKeyMaterial struct {
	Policy        json.RawMessage `json:"policy"`
	ContextMemory json.RawMessage `json:"context_memory"`
	Tenant        json.RawMessage `json:"tenant"`
	Authorization json.RawMessage `json:"authorization"`
	Release       json.RawMessage `json:"release"`
}

// ProviderCacheExperimentSpec freezes one cold/warm/hot/concurrent/
// invalidation experiment. BaseRequest is reused with distinct idempotency
// keys; InvalidatedRequest or its key material must change the complete cache
// key.
type ProviderCacheExperimentSpec struct {
	CaseID                 string                           `json:"case_id"`
	Arm                    string                           `json:"arm"`
	BaseRequest            agentsdk.ConversationStepRequest `json:"base_request"`
	InvalidatedRequest     agentsdk.ConversationStepRequest `json:"invalidated_request"`
	BaseKeyMaterial        ProviderCacheKeyMaterial         `json:"base_key_material"`
	InvalidatedKeyMaterial ProviderCacheKeyMaterial         `json:"invalidated_key_material"`
	ConcurrentRequests     int                              `json:"concurrent_requests"`
}

type ProviderCacheModelFactory interface {
	NewProviderCacheModel(context.Context, string) (agentsdk.ConversationModel, error)
}

type ProviderCacheModelFactoryFunc func(context.Context, string) (agentsdk.ConversationModel, error)

func (fn ProviderCacheModelFactoryFunc) NewProviderCacheModel(ctx context.Context, requestID string) (agentsdk.ConversationModel, error) {
	if fn == nil {
		return nil, fmt.Errorf("Provider cache model factory is nil")
	}
	return fn(ctx, requestID)
}

type ProviderCacheExperimentResult struct {
	Evidence ProviderCacheEvidence `json:"evidence"`
	Report   ProviderCacheReport   `json:"report"`
	Passed   bool                  `json:"passed"`
	Failures []string              `json:"failures,omitempty"`
}

// ProviderCacheExperimentRunner owns the live experiment ordering and the
// conversion from redacted Provider records into cache observations. Physical
// token, latency and cost metrics are never accepted from the caller.
type ProviderCacheExperimentRunner struct {
	models    ProviderCacheModelFactory
	prices    ProviderCachePriceTable
	evaluator *ProviderCacheEvaluator
}

func NewProviderCacheExperimentRunner(models ProviderCacheModelFactory, prices ProviderCachePriceTable) (*ProviderCacheExperimentRunner, error) {
	if models == nil {
		return nil, fmt.Errorf("Provider cache model factory is required")
	}
	if err := prices.Validate(); err != nil {
		return nil, err
	}
	return &ProviderCacheExperimentRunner{models: models, prices: prices, evaluator: NewProviderCacheEvaluator()}, nil
}

func (runner *ProviderCacheExperimentRunner) Run(ctx context.Context, suite Suite, spec ProviderCacheExperimentSpec) (ProviderCacheExperimentResult, error) {
	if runner == nil || runner.models == nil || runner.evaluator == nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("Provider cache experiment runner is incomplete")
	}
	if _, err := Evaluate(suite); err != nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("evaluate suite before Provider cache experiment: %w", err)
	}
	expectedModel, err := providerCacheExperimentModel(suite, spec.CaseID, spec.Arm)
	if err != nil {
		return ProviderCacheExperimentResult{}, err
	}
	if spec.ConcurrentRequests < 2 || spec.ConcurrentRequests > 32 {
		return ProviderCacheExperimentResult{}, fmt.Errorf("Provider cache concurrent request count must be between 2 and 32")
	}
	baseBinding, err := providerCacheRequestBinding(spec.BaseRequest, spec.BaseKeyMaterial)
	if err != nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("bind Provider cache base request: %w", err)
	}
	invalidatedBinding, err := providerCacheRequestBinding(spec.InvalidatedRequest, spec.InvalidatedKeyMaterial)
	if err != nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("bind Provider cache invalidated request: %w", err)
	}
	if baseBinding.cacheKeySHA256 == invalidatedBinding.cacheKeySHA256 {
		return ProviderCacheExperimentResult{}, fmt.Errorf("Provider cache invalidation did not change the complete cache key")
	}
	if err = validateProviderCacheRequestModel(spec.BaseRequest, expectedModel); err != nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("validate Provider cache base request: %w", err)
	}
	if err = validateProviderCacheRequestModel(spec.InvalidatedRequest, expectedModel); err != nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("validate Provider cache invalidated request: %w", err)
	}

	// These calls are deliberately ordered because cold, first warm hit and
	// stable hot are different cache states and cannot be batched together.
	cold, coldBatch, err := runner.executeOne(ctx, suite, spec, expectedModel, "cold", CachePhaseCold, "", spec.BaseRequest, baseBinding, false)
	if err != nil {
		return ProviderCacheExperimentResult{}, err
	}
	warm, warmBatch, err := runner.executeOne(ctx, suite, spec, expectedModel, "warm-first-hit", CachePhaseWarmFirstHit, "", spec.BaseRequest, baseBinding, false)
	if err != nil {
		return ProviderCacheExperimentResult{}, err
	}
	hot, hotBatch, err := runner.executeOne(ctx, suite, spec, expectedModel, "stable-hot", CachePhaseStableHot, "", spec.BaseRequest, baseBinding, false)
	if err != nil {
		return ProviderCacheExperimentResult{}, err
	}
	concurrentObservations, concurrentBatches, err := runner.executeConcurrent(ctx, suite, spec, expectedModel, spec.BaseRequest, baseBinding)
	if err != nil {
		return ProviderCacheExperimentResult{}, err
	}
	scopeChanged := baseBinding.tenantSHA256 != invalidatedBinding.tenantSHA256 || baseBinding.authorizationSHA256 != invalidatedBinding.authorizationSHA256 || baseBinding.releaseSHA256 != invalidatedBinding.releaseSHA256
	invalidated, invalidatedBatch, err := runner.executeOne(ctx, suite, spec, expectedModel, "post-invalidation", CachePhasePostInvalidation, "", spec.InvalidatedRequest, invalidatedBinding, scopeChanged)
	if err != nil {
		return ProviderCacheExperimentResult{}, err
	}

	observations := make([]ProviderCacheObservation, 0, 4+len(concurrentObservations))
	observations = append(observations, cold, warm, hot)
	observations = append(observations, concurrentObservations...)
	observations = append(observations, invalidated)
	providerCalls := make([]ExternalProviderCallBatch, 0, 4+len(concurrentBatches))
	providerCalls = append(providerCalls, coldBatch, warmBatch, hotBatch)
	providerCalls = append(providerCalls, concurrentBatches...)
	providerCalls = append(providerCalls, invalidatedBatch)
	endpointSHA256, err := providerCacheExperimentEndpoint(providerCalls)
	if err != nil {
		return ProviderCacheExperimentResult{}, err
	}
	evidence, err := runner.evaluator.Build(suite, runner.prices, endpointSHA256, observations, providerCalls)
	if err != nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("build Provider cache experiment evidence: %w", err)
	}
	report, err := runner.evaluator.Verify(suite, endpointSHA256, evidence)
	if err != nil {
		return ProviderCacheExperimentResult{}, fmt.Errorf("verify Provider cache experiment evidence: %w", err)
	}
	failures := providerCacheGateFailures(report)
	return ProviderCacheExperimentResult{Evidence: evidence, Report: report, Passed: len(failures) == 0, Failures: failures}, nil
}

func (runner *ProviderCacheExperimentRunner) executeConcurrent(ctx context.Context, suite Suite, spec ProviderCacheExperimentSpec, model Model, request agentsdk.ConversationStepRequest, binding providerCacheRequestBindingValue) ([]ProviderCacheObservation, []ExternalProviderCallBatch, error) {
	const groupID = "same-key-1"
	observations := make([]ProviderCacheObservation, spec.ConcurrentRequests)
	batches := make([]ExternalProviderCallBatch, spec.ConcurrentRequests)
	errs := make([]error, spec.ConcurrentRequests)
	start := make(chan struct{})
	var ready sync.WaitGroup
	var done sync.WaitGroup
	ready.Add(spec.ConcurrentRequests)
	done.Add(spec.ConcurrentRequests)
	for index := 0; index < spec.ConcurrentRequests; index++ {
		index := index
		go func() {
			defer done.Done()
			ready.Done()
			select {
			case <-ctx.Done():
				errs[index] = ctx.Err()
				return
			case <-start:
			}
			requestID := fmt.Sprintf("concurrent-%03d", index+1)
			observations[index], batches[index], errs[index] = runner.executeOne(ctx, suite, spec, model, requestID, CachePhaseConcurrentSameKey, groupID, request, binding, false)
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, nil, fmt.Errorf("execute concurrent Provider cache batch: %w", err)
	}
	return observations, batches, nil
}

func (runner *ProviderCacheExperimentRunner) executeOne(ctx context.Context, suite Suite, spec ProviderCacheExperimentSpec, expectedModel Model, requestID, phase, groupID string, request agentsdk.ConversationStepRequest, binding providerCacheRequestBindingValue, crossScopeCandidate bool) (ProviderCacheObservation, ExternalProviderCallBatch, error) {
	if err := ctx.Err(); err != nil {
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, err
	}
	base, err := runner.models.NewProviderCacheModel(ctx, requestID)
	if err != nil {
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, fmt.Errorf("create Provider cache model for %s: %w", requestID, err)
	}
	recorder, err := NewExternalProviderRecorder(base)
	if err != nil {
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, fmt.Errorf("record Provider cache model for %s: %w", requestID, err)
	}
	identity := recorder.ConversationModelIdentity()
	if identity.Provider != expectedModel.Provider || identity.Protocol != expectedModel.Protocol || identity.Model != expectedModel.Model || identity.Fingerprint != expectedModel.Fingerprint {
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, fmt.Errorf("Provider cache model for %s drifted from the suite identity", requestID)
	}
	request.ConversationID = ""
	request, err = bindProviderCacheScope(request, binding.providerScopeSHA256)
	if err != nil {
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, fmt.Errorf("bind Provider cache wire scope for %s: %w", requestID, err)
	}
	request.IdempotencyKey, err = providerCacheExperimentIdempotencyKey(suite, spec, requestID)
	if err != nil {
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, fmt.Errorf("build Provider cache idempotency key for %s: %w", requestID, err)
	}
	_, callErr := recorder.StreamConversationStep(ctx, request, func(agentsdk.ConversationModelEvent) error { return nil })
	batch, batchErr := recorder.Batch(ExternalProviderCallScope{
		SuiteID: suite.ID, Split: suite.Split, CaseID: strings.TrimSpace(spec.CaseID), Arm: strings.TrimSpace(spec.Arm),
		Workload: ProviderWorkloadCache, RequestID: requestID,
	})
	if callErr != nil || batchErr != nil {
		var failures []error
		if callErr != nil {
			failures = append(failures, fmt.Errorf("execute Provider cache request %s: %w", requestID, callErr))
		}
		if batchErr != nil {
			failures = append(failures, fmt.Errorf("freeze Provider cache request %s: %w", requestID, batchErr))
		}
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, errors.Join(failures...)
	}
	if len(batch.Calls) != 1 {
		return ProviderCacheObservation{}, ExternalProviderCallBatch{}, fmt.Errorf("Provider cache request %s recorded %d calls, want 1", requestID, len(batch.Calls))
	}
	call := batch.Calls[0]
	observation := ProviderCacheObservation{
		CaseID: strings.TrimSpace(spec.CaseID), Arm: strings.TrimSpace(spec.Arm), RequestID: requestID,
		ProviderCallIssued: true, ProviderRecordSHA256: batch.SHA256, ProviderRequestSHA256: call.RequestSHA256,
		ProviderSucceeded: call.Succeeded, ProviderCostMicros: call.CostMicros, Phase: phase, ConcurrentGroupID: groupID,
		CacheEligible: call.InputTokens > 0, CacheHit: call.CacheReadTokens > 0,
		InputTokens: call.InputTokens, CacheReadTokens: call.CacheReadTokens, CacheWriteTokens: call.CacheWriteTokens,
		TTFTMillis: providerMicrosToMillis(call.FirstTokenMicros), DurationMillis: providerMicrosToMillis(call.DurationMicros),
		CacheKeySHA256: binding.cacheKeySHA256, ProviderScopeSHA256: binding.providerScopeSHA256,
		ModelSHA256: binding.modelSHA256, PromptSHA256: binding.promptSHA256,
		ToolCatalogSHA256: binding.toolCatalogSHA256, PolicySHA256: binding.policySHA256,
		ContextMemorySHA256: binding.contextMemorySHA256, TenantSHA256: binding.tenantSHA256,
		AuthorizationSHA256: binding.authorizationSHA256, ReleaseSHA256: binding.releaseSHA256,
	}
	observation.CrossScopeHit = crossScopeCandidate && observation.CacheHit
	return observation, batch, nil
}

type providerCacheRequestBindingValue struct {
	cacheKeySHA256      string
	providerScopeSHA256 string
	modelSHA256         string
	promptSHA256        string
	toolCatalogSHA256   string
	policySHA256        string
	contextMemorySHA256 string
	tenantSHA256        string
	authorizationSHA256 string
	releaseSHA256       string
}

func providerCacheRequestBinding(request agentsdk.ConversationStepRequest, material ProviderCacheKeyMaterial) (providerCacheRequestBindingValue, error) {
	digestMaterial := func(name string, value json.RawMessage) (string, error) {
		if len(value) == 0 || !json.Valid(value) || strings.TrimSpace(string(value)) == "null" {
			return "", fmt.Errorf("%s material is not valid JSON", name)
		}
		digest, err := digestEvaluationValue(value)
		if err != nil {
			return "", fmt.Errorf("digest %s material: %w", name, err)
		}
		return digest, nil
	}
	modelSHA256, err := digestEvaluationValue(struct {
		Identity     agentsdk.ConversationModelIdentity     `json:"identity"`
		Capabilities agentsdk.ConversationModelCapabilities `json:"capabilities"`
		Reasoning    string                                 `json:"reasoning"`
	}{request.ModelIdentity, request.ModelCapabilities, request.ReasoningEffort})
	if err != nil {
		return providerCacheRequestBindingValue{}, fmt.Errorf("digest model: %w", err)
	}
	promptSHA256, err := digestEvaluationValue(struct {
		Messages         []agentsdk.ConversationStepMessage      `json:"messages"`
		RequireToolCall  bool                                    `json:"require_tool_call"`
		MaxOutputBytes   int                                     `json:"max_output_bytes"`
		MaxOutputTokens  int                                     `json:"max_output_tokens"`
		MaxArgumentBytes int                                     `json:"max_argument_bytes"`
		MaxToolCalls     int                                     `json:"max_tool_calls"`
		MaxParallelTools int                                     `json:"max_parallel_tools"`
		OutputCorrection *agentsdk.ConversationOutputCorrection  `json:"output_correction"`
		Compaction       *agentsdk.ConversationContextCompaction `json:"compaction"`
	}{request.Messages, request.RequireToolCall, request.MaxOutputBytes, request.MaxOutputTokens, request.MaxArgumentBytes, request.MaxToolCalls, request.MaxParallelTools, request.OutputCorrection, request.Compaction})
	if err != nil {
		return providerCacheRequestBindingValue{}, fmt.Errorf("digest prompt: %w", err)
	}
	toolCatalogSHA256, err := digestEvaluationValue(request.Tools)
	if err != nil {
		return providerCacheRequestBindingValue{}, fmt.Errorf("digest tool catalog: %w", err)
	}
	contextMaterialSHA256, err := digestMaterial("context/memory", material.ContextMemory)
	if err != nil {
		return providerCacheRequestBindingValue{}, err
	}
	contextMemorySHA256, err := digestEvaluationValue(struct {
		Sources  []agentsdk.ConversationRunReference   `json:"sources"`
		Context  *agentsdk.ConversationContextManifest `json:"context"`
		Window   *agentsdk.ConversationContextWindow   `json:"window"`
		Material string                                `json:"material_sha256"`
	}{request.ContextSources, request.Context, request.ContextWindow, contextMaterialSHA256})
	if err != nil {
		return providerCacheRequestBindingValue{}, fmt.Errorf("digest context/memory projection: %w", err)
	}
	policySHA256, err := digestMaterial("policy", material.Policy)
	if err != nil {
		return providerCacheRequestBindingValue{}, err
	}
	tenantSHA256, err := digestMaterial("tenant", material.Tenant)
	if err != nil {
		return providerCacheRequestBindingValue{}, err
	}
	authorizationSHA256, err := digestMaterial("authorization", material.Authorization)
	if err != nil {
		return providerCacheRequestBindingValue{}, err
	}
	releaseSHA256, err := digestMaterial("release", material.Release)
	if err != nil {
		return providerCacheRequestBindingValue{}, err
	}
	observation := ProviderCacheObservation{
		ModelSHA256: modelSHA256, PromptSHA256: promptSHA256, ToolCatalogSHA256: toolCatalogSHA256,
		PolicySHA256: policySHA256, ContextMemorySHA256: contextMemorySHA256, TenantSHA256: tenantSHA256,
		AuthorizationSHA256: authorizationSHA256, ReleaseSHA256: releaseSHA256,
	}
	cacheKeySHA256, err := ProviderCacheKeySHA256(observation)
	if err != nil {
		return providerCacheRequestBindingValue{}, err
	}
	providerScopeSHA256, err := ProviderCacheScopeSHA256(observation)
	if err != nil {
		return providerCacheRequestBindingValue{}, err
	}
	return providerCacheRequestBindingValue{
		cacheKeySHA256: cacheKeySHA256, providerScopeSHA256: providerScopeSHA256,
		modelSHA256: modelSHA256, promptSHA256: promptSHA256,
		toolCatalogSHA256: toolCatalogSHA256, policySHA256: policySHA256, contextMemorySHA256: contextMemorySHA256,
		tenantSHA256: tenantSHA256, authorizationSHA256: authorizationSHA256, releaseSHA256: releaseSHA256,
	}, nil
}

func bindProviderCacheScope(request agentsdk.ConversationStepRequest, scopeSHA256 string) (agentsdk.ConversationStepRequest, error) {
	scopeSHA256 = strings.ToLower(strings.TrimSpace(scopeSHA256))
	if !validSHA256(scopeSHA256) {
		return agentsdk.ConversationStepRequest{}, fmt.Errorf("Provider cache scope digest is invalid")
	}
	insertAt := 0
	for insertAt < len(request.Messages) && request.Messages[insertAt].Role == "system" {
		insertAt++
	}
	messages := make([]agentsdk.ConversationStepMessage, len(request.Messages)+1)
	copy(messages, request.Messages[:insertAt])
	messages[insertAt] = agentsdk.ConversationStepMessage{Role: "system", Content: providerCacheScopeMarkerNotice + providerCacheScopeMarkerPrefix + scopeSHA256 + providerCacheScopeMarkerSuffix}
	copy(messages[insertAt+1:], request.Messages[insertAt:])
	request.Messages = messages
	return request, nil
}

func providerCacheExperimentModel(suite Suite, caseID, arm string) (Model, error) {
	caseID, arm = strings.TrimSpace(caseID), strings.TrimSpace(arm)
	for _, test := range suite.Cases {
		if test.ID != caseID {
			continue
		}
		for _, run := range test.Runs {
			if run.Arm == arm {
				return run.Model, nil
			}
		}
		return Model{}, fmt.Errorf("Provider cache experiment arm %s is not in case %s", arm, caseID)
	}
	return Model{}, fmt.Errorf("Provider cache experiment case %s is not in the suite", caseID)
}

func validateProviderCacheRequestModel(request agentsdk.ConversationStepRequest, expected Model) error {
	identity := request.ModelIdentity
	if identity.Provider != expected.Provider || identity.Protocol != expected.Protocol || identity.Model != expected.Model || identity.Fingerprint != expected.Fingerprint || strings.TrimSpace(request.ReasoningEffort) != expected.ReasoningEffort {
		return fmt.Errorf("request model identity or reasoning effort differs from the suite")
	}
	if len(request.Messages) == 0 || request.MaxOutputBytes < 1 || request.MaxOutputTokens < 1 {
		return fmt.Errorf("request prompt or output limit is incomplete")
	}
	return nil
}

func providerCacheExperimentIdempotencyKey(suite Suite, spec ProviderCacheExperimentSpec, requestID string) (string, error) {
	digest, err := digestEvaluationValue(struct {
		SuiteID   string `json:"suite_id"`
		Split     string `json:"split"`
		CaseID    string `json:"case_id"`
		Arm       string `json:"arm"`
		RequestID string `json:"request_id"`
	}{suite.ID, suite.Split, strings.TrimSpace(spec.CaseID), strings.TrimSpace(spec.Arm), requestID})
	if err != nil {
		return "", err
	}
	return "provider-cache:" + digest, nil
}

func providerCacheExperimentEndpoint(batches []ExternalProviderCallBatch) (string, error) {
	if len(batches) == 0 {
		return "", fmt.Errorf("Provider cache experiment recorded no Provider calls")
	}
	want := batches[0].EndpointSHA256
	if !validSHA256(want) {
		return "", fmt.Errorf("Provider cache experiment endpoint digest is invalid")
	}
	for index := 1; index < len(batches); index++ {
		if batches[index].EndpointSHA256 != want {
			return "", fmt.Errorf("Provider cache experiment batch %d changed endpoint", index)
		}
	}
	return want, nil
}
