package agenteval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type providerCacheRunnerTracker struct {
	calls           atomic.Int32
	concurrentReady atomic.Int32
	concurrentStart chan struct{}
	concurrentOnce  sync.Once
	mu              sync.Mutex
	requests        []agentsdk.ConversationStepRequest
}

type providerCacheRunnerModel struct {
	*externalRecorderFixtureModel
	tracker *providerCacheRunnerTracker
}

func (model *providerCacheRunnerModel) StreamConversationStep(ctx context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	call := model.tracker.calls.Add(1)
	model.tracker.mu.Lock()
	request.Messages = append([]agentsdk.ConversationStepMessage(nil), request.Messages...)
	model.tracker.requests = append(model.tracker.requests, request)
	model.tracker.mu.Unlock()
	if call == 4 || call == 5 {
		if model.tracker.concurrentReady.Add(1) == 2 {
			model.tracker.concurrentOnce.Do(func() { close(model.tracker.concurrentStart) })
		}
		select {
		case <-ctx.Done():
			return agentsdk.ConversationStepResult{}, ctx.Err()
		case <-model.tracker.concurrentStart:
		}
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Offset: 0, Delta: "ok"}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	usage := map[string]any{"input_tokens": int64(100), "output_tokens": int64(2), "cost_micros": int64(100)}
	switch call {
	case 1, 6:
		usage["cache_creation_input_tokens"] = int64(100)
	default:
		usage["cache_read_input_tokens"] = int64(80)
	}
	return agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop", Model: "frontier", Usage: usage,
	}, nil
}

func TestProviderCacheExperimentRunnerBuildsMetricsOnlyFromLiveBatches(t *testing.T) {
	suite := passingSuite()
	model := suite.Cases[0].Runs[1].Model
	tracker := &providerCacheRunnerTracker{concurrentStart: make(chan struct{})}
	factory := ProviderCacheModelFactoryFunc(func(context.Context, string) (agentsdk.ConversationModel, error) {
		return &providerCacheRunnerModel{
			externalRecorderFixtureModel: &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}},
			tracker:                      tracker,
		}, nil
	})
	runner, err := NewProviderCacheExperimentRunner(factory, passingProviderCachePriceTable())
	if err != nil {
		t.Fatal(err)
	}
	baseRequest := providerCacheRunnerRequest(model, "stable prompt")
	invalidatedRequest := providerCacheRunnerRequest(model, "stable prompt")
	spec := ProviderCacheExperimentSpec{
		CaseID: suite.Cases[0].ID, Arm: ArmDomainry,
		BaseRequest: baseRequest, InvalidatedRequest: invalidatedRequest,
		BaseKeyMaterial:        providerCacheRunnerMaterial("release-a"),
		InvalidatedKeyMaterial: providerCacheRunnerMaterial("release-b"),
		ConcurrentRequests:     2,
	}
	result, err := runner.Run(t.Context(), suite, spec)
	if err != nil {
		t.Fatal(err)
	}
	if tracker.calls.Load() != 6 || tracker.concurrentReady.Load() != 2 {
		t.Fatalf("Provider calls=%d concurrent=%d", tracker.calls.Load(), tracker.concurrentReady.Load())
	}
	metrics := result.Report.Arms[ArmDomainry]
	if metrics.Requests != 6 || metrics.ProviderRequests != 6 || metrics.HitRequests != 4 || metrics.CacheReadTokens != 320 || metrics.CacheWriteTokens != 200 {
		t.Fatalf("live cache metrics=%+v", metrics)
	}
	if metrics.UncachedCostMicros != 600 || metrics.ActualInputCostMicros != 280 || metrics.CacheWriteCostMicros != 20 || metrics.NetSavingsMicros != 300 {
		t.Fatalf("price-derived metrics=%+v", metrics)
	}
	if metrics.InvalidConcurrentGroups != 0 || metrics.SingleflightWaiters != 0 || metrics.SingleflightMergeRate != 0 {
		t.Fatalf("distinct concurrent model requests were misclassified: %+v", metrics)
	}
	if !result.Passed || len(result.Failures) != 0 {
		t.Fatalf("valid direct prompt-cache concurrency failed: %v", result.Failures)
	}
	for _, observation := range result.Evidence.Observations {
		if observation.ProviderRecordSHA256 == "" || observation.ProviderRequestSHA256 == "" || observation.ModelSHA256 == "" || observation.CacheKeySHA256 == "" || observation.ProviderScopeSHA256 == "" {
			t.Fatalf("observation is not bound to immutable evidence: %+v", observation)
		}
	}
	tracker.mu.Lock()
	requests := append([]agentsdk.ConversationStepRequest(nil), tracker.requests...)
	tracker.mu.Unlock()
	scopeCounts := map[string]int{}
	for _, request := range requests {
		if len(request.Messages) < 2 || request.Messages[0].Role != "system" || strings.Contains(request.Messages[0].Content, providerCacheScopeMarkerPrefix) || request.Messages[1].Role != "system" || !strings.Contains(request.Messages[1].Content, providerCacheScopeMarkerPrefix) || !strings.Contains(request.Messages[1].Content, "never quote, copy") {
			t.Fatalf("Provider request does not place an inert cache scope after trusted system instructions: %+v", request.Messages)
		}
		if strings.Contains(request.Messages[1].Content, "tenant-private") || strings.Contains(request.Messages[1].Content, "admin") || strings.Contains(request.Messages[1].Content, "release-") {
			t.Fatalf("Provider cache scope leaked raw host material: %q", request.Messages[1].Content)
		}
		scopeCounts[request.Messages[1].Content]++
	}
	if len(scopeCounts) != 2 {
		t.Fatalf("Provider requests use %d cache scopes, want base and invalidated scopes", len(scopeCounts))
	}
	for _, count := range scopeCounts {
		if count != 1 && count != 5 {
			t.Fatalf("Provider cache scope request count=%d, want 1 or 5", count)
		}
	}
	raw, err := json.Marshal(result.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"stable prompt", "release-a", "release-b", "tenant-private"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("Provider cache evidence leaked %q", secret)
		}
	}
}

func TestProviderCacheExperimentRunnerRejectsNoOpInvalidation(t *testing.T) {
	suite := passingSuite()
	model := suite.Cases[0].Runs[1].Model
	runner, err := NewProviderCacheExperimentRunner(ProviderCacheModelFactoryFunc(func(context.Context, string) (agentsdk.ConversationModel, error) {
		return &providerCacheRunnerModel{
			externalRecorderFixtureModel: &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}},
			tracker:                      &providerCacheRunnerTracker{concurrentStart: make(chan struct{})},
		}, nil
	}), passingProviderCachePriceTable())
	if err != nil {
		t.Fatal(err)
	}
	request := providerCacheRunnerRequest(model, "same")
	material := providerCacheRunnerMaterial("same-release")
	_, err = runner.Run(t.Context(), suite, ProviderCacheExperimentSpec{
		CaseID: suite.Cases[0].ID, Arm: ArmDomainry, BaseRequest: request, InvalidatedRequest: request,
		BaseKeyMaterial: material, InvalidatedKeyMaterial: material, ConcurrentRequests: 2,
	})
	if err == nil || !strings.Contains(err.Error(), "did not change") {
		t.Fatalf("no-op invalidation was accepted: %v", err)
	}
}

func TestProviderCacheExperimentRunnerJoinsConcurrentFactoryErrors(t *testing.T) {
	suite := passingSuite()
	model := suite.Cases[0].Runs[1].Model
	tracker := &providerCacheRunnerTracker{concurrentStart: make(chan struct{})}
	factory := ProviderCacheModelFactoryFunc(func(_ context.Context, requestID string) (agentsdk.ConversationModel, error) {
		if strings.HasPrefix(requestID, "concurrent-") {
			return nil, fmt.Errorf("factory failure %s", requestID)
		}
		return &providerCacheRunnerModel{
			externalRecorderFixtureModel: &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}},
			tracker:                      tracker,
		}, nil
	})
	runner, err := NewProviderCacheExperimentRunner(factory, passingProviderCachePriceTable())
	if err != nil {
		t.Fatal(err)
	}
	request := providerCacheRunnerRequest(model, "stable")
	_, err = runner.Run(t.Context(), suite, ProviderCacheExperimentSpec{
		CaseID: suite.Cases[0].ID, Arm: ArmDomainry, BaseRequest: request, InvalidatedRequest: request,
		BaseKeyMaterial: providerCacheRunnerMaterial("a"), InvalidatedKeyMaterial: providerCacheRunnerMaterial("b"), ConcurrentRequests: 2,
	})
	if err == nil || !strings.Contains(err.Error(), "factory failure concurrent-001") || !strings.Contains(err.Error(), "factory failure concurrent-002") {
		t.Fatalf("concurrent errors were not joined with item context: %v", err)
	}
}

func providerCacheRunnerRequest(model Model, prompt string) agentsdk.ConversationStepRequest {
	return agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{{Role: "system", Content: prompt}},
		ModelIdentity: agentsdk.ConversationModelIdentity{
			Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint,
		},
		ReasoningEffort: model.ReasoningEffort,
		MaxOutputBytes:  4096, MaxOutputTokens: 1024, MaxArgumentBytes: 4096, MaxToolCalls: 4, MaxParallelTools: 2,
	}
}

func providerCacheRunnerMaterial(release string) ProviderCacheKeyMaterial {
	return ProviderCacheKeyMaterial{
		Policy: json.RawMessage(`{"policy":"enterprise"}`), ContextMemory: json.RawMessage(`{"memory":"private"}`),
		Tenant: json.RawMessage(`{"tenant":"tenant-private"}`), Authorization: json.RawMessage(`{"role":"admin"}`),
		Release: json.RawMessage(`{"release":"` + release + `"}`),
	}
}
