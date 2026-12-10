//go:build !race

package application

import (
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

var benchmarkConversationContextBuild agentharness.ContextBuild

func BenchmarkConversationModelContextBuild(b *testing.B) {
	for _, fragments := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("fragments_%03d", fragments), func(b *testing.B) {
			service, messages, manifest := benchmarkConversationContextFixture(b, fragments)
			b.ReportAllocs()
			b.ResetTimer()
			for iteration := 0; iteration < b.N; iteration++ {
				build, err := service.buildConversationContextContributions(messages, manifest, 8<<20, 100)
				if err != nil {
					b.Fatalf("build Conversation model context: %v", err)
				}
				benchmarkConversationContextBuild = build
			}
			b.ReportMetric(float64(fragments), "fragments/op")
		})
	}
}

func BenchmarkConversationModelContextLineageAuthorization(b *testing.B) {
	for _, fragments := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("fragments_%03d", fragments), func(b *testing.B) {
			service, messages, manifest := benchmarkConversationContextFixture(b, fragments)
			build, err := service.buildConversationContextContributions(messages, manifest, 8<<20, 100)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for iteration := 0; iteration < b.N; iteration++ {
				if err = admitConversationContextBuild(build, "benchmark-authorization-epoch", 100); err != nil {
					b.Fatalf("authorize Conversation model context lineage: %v", err)
				}
			}
			b.ReportMetric(float64(fragments), "fragments/op")
		})
	}
}

func TestConversationModelContextHotPathAllocationBudget(t *testing.T) {
	service, messages, manifest := benchmarkConversationContextFixture(t, 100)
	var buildErr error
	buildAllocations := testing.AllocsPerRun(5, func() {
		benchmarkConversationContextBuild, buildErr = service.buildConversationContextContributions(messages, manifest, 8<<20, 100)
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	if buildAllocations > 20_000 {
		t.Fatalf("Conversation context build allocation regression: got %.0f allocs/op, budget 20000", buildAllocations)
	}
	var admissionErr error
	admissionAllocations := testing.AllocsPerRun(20, func() {
		admissionErr = admitConversationContextBuild(benchmarkConversationContextBuild, "allocation-budget-epoch", 100)
	})
	if admissionErr != nil {
		t.Fatal(admissionErr)
	}
	if admissionAllocations > 20 {
		t.Fatalf("Conversation context authorization allocation regression: got %.0f allocs/op, budget 20", admissionAllocations)
	}
}

func benchmarkConversationContextFixture(testingContext testing.TB, size int) (*ConversationService, []conversationContextMessageView, *agentsdk.ConversationContextManifest) {
	testingContext.Helper()
	if size < 1 {
		testingContext.Fatal("Conversation context benchmark size is invalid")
	}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	messages := make([]conversationContextMessageView, size)
	manifest := &agentsdk.ConversationContextManifest{Version: 1, Sources: make([]agentsdk.ConversationContextSourceReference, size)}
	for index := 0; index < size; index++ {
		key := fmt.Sprintf("benchmark.context.%03d", index)
		message, err := conversationContextObjectMessage(conversationContextObjectSpec{
			Authority: authority, ConversationID: "benchmark-conversation", IDPrefix: fmt.Sprintf("benchmark-%03d", index),
			Kind: agentharness.ContextKindData, Trust: agentharness.ContextTrustUntrustedData, OriginClass: agentharness.ContextOriginExternalData,
			Locator: "benchmark-context:" + key, Revision: "revision-1",
			Payload: map[string]any{"context_type": "benchmark_context", "index": index, "value": "stable benchmark payload"},
		})
		if err != nil {
			testingContext.Fatalf("freeze Conversation context benchmark fragment %d: %v", index, err)
		}
		messages[index] = conversationContextMessageView{role: message.Role, content: message.Content, contextSourceKey: key}
		manifest.Sources[index] = agentsdk.ConversationContextSourceReference{Key: key, Refresh: agentsdk.ConversationContextRefreshStep, Order: index}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ContextBytes: 8 << 20}}})
	return service, messages, manifest
}
