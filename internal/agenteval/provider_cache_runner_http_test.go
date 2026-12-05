package agenteval

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	modeladapter "github.com/domainry/domainry-agent/internal/adapters/model"
)

func TestProviderCacheExperimentRunnerUsesProductionHTTPStreamingAdapter(t *testing.T) {
	var requests atomic.Int32
	var concurrentReady atomic.Int32
	concurrentStart := make(chan struct{})
	var concurrentOnce sync.Once
	scopeCounts := map[string]int{}
	var scopeMu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		call := requests.Add(1)
		if request.Header.Get("Idempotency-Key") == "" {
			t.Error("production cache probe has no idempotency key")
		}
		var payload struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode production cache probe: %v", err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if !payload.Stream {
			t.Error("production cache probe did not preserve streaming")
		}
		if len(payload.Messages) < 2 || payload.Messages[0].Role != "system" || strings.Contains(payload.Messages[0].Content, providerCacheScopeMarkerPrefix) || payload.Messages[1].Role != "system" || !strings.Contains(payload.Messages[1].Content, providerCacheScopeMarkerPrefix) {
			t.Errorf("production cache probe has no inert cache scope after trusted system instructions: %+v", payload.Messages)
		} else {
			scopeMu.Lock()
			scopeCounts[payload.Messages[1].Content]++
			scopeMu.Unlock()
		}
		if call == 4 || call == 5 {
			if concurrentReady.Add(1) == 2 {
				concurrentOnce.Do(func() { close(concurrentStart) })
			}
			select {
			case <-request.Context().Done():
				return
			case <-concurrentStart:
			}
		}
		usage := map[string]any{"prompt_tokens": 100, "completion_tokens": 2, "cost_micros": 100}
		if call == 1 || call == 6 {
			usage["cache_creation_input_tokens"] = 100
		} else {
			usage["prompt_tokens_details"] = map[string]any{"cached_tokens": 80}
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"model\":\"served\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(writer, "data: {\"model\":\"served\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		usageJSON, err := json.Marshal(map[string]any{"choices": []any{}, "usage": usage})
		if err != nil {
			t.Errorf("encode cache usage: %v", err)
			return
		}
		fmt.Fprintf(writer, "data: %s\n\n", usageJSON)
		fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()

	config := modeladapter.ConversationModelConfig{
		Provider: modeladapter.ConversationProviderCompatible, Protocol: modeladapter.ConversationProtocolChat,
		URL: server.URL, Model: "cache-live", MaxOutputTokens: 1024, ContextTokenLimit: 128_000,
		ReasoningEfforts: []string{"high"}, DefaultReasoningEffort: "high", Client: server.Client(),
	}
	probe, err := modeladapter.NewConversationModel(config)
	if err != nil {
		t.Fatal(err)
	}
	identity := probe.ConversationModelIdentity()
	model := Model{Provider: identity.Provider, Protocol: identity.Protocol, Model: identity.Model, Fingerprint: identity.Fingerprint, ReasoningEffort: probe.ConversationModelDefaultReasoningEffort()}
	suite := passingSuite()
	for caseIndex := range suite.Cases {
		for runIndex := range suite.Cases[caseIndex].Runs {
			suite.Cases[caseIndex].Runs[runIndex].Model = model
		}
	}
	factory := ProviderCacheModelFactoryFunc(func(context.Context, string) (agentsdk.ConversationModel, error) {
		return modeladapter.NewConversationModel(config)
	})
	runner, err := NewProviderCacheExperimentRunner(factory, passingProviderCachePriceTable(model.Model))
	if err != nil {
		t.Fatal(err)
	}
	base := providerCacheRunnerRequest(model, "stable production cache prefix")
	base.ModelCapabilities = probe.ConversationModelCapabilities()
	invalidated := base
	result, err := runner.Run(t.Context(), suite, ProviderCacheExperimentSpec{
		CaseID: suite.Cases[0].ID, Arm: ArmDomainry,
		BaseRequest: base, InvalidatedRequest: invalidated,
		BaseKeyMaterial: providerCacheRunnerMaterial("http-release-a"), InvalidatedKeyMaterial: providerCacheRunnerMaterial("http-release-b"),
		ConcurrentRequests: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	metrics := result.Report.Arms[ArmDomainry]
	if !result.Passed || requests.Load() != 6 || concurrentReady.Load() != 2 || metrics.CacheReadTokens != 320 || metrics.CacheWriteTokens != 200 || metrics.TTFTP95Millis < 1 {
		t.Fatalf("requests=%d concurrent=%d metrics=%+v", requests.Load(), concurrentReady.Load(), metrics)
	}
	scopeMu.Lock()
	defer scopeMu.Unlock()
	if len(scopeCounts) != 2 {
		t.Fatalf("production HTTP requests used %d cache scopes, want base and invalidated scopes", len(scopeCounts))
	}
	for _, count := range scopeCounts {
		if count != 1 && count != 5 {
			t.Fatalf("production HTTP cache scope request count=%d, want 1 or 5", count)
		}
	}
}
