package application

import (
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func TestConversationContextContributorsUnifyHistoryAttachmentMemoryProductAndPeer(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	claim := persistence.ConversationClaim{Authority: authority, Run: agentsdk.ConversationRun{ID: "run", ConversationID: "conversation", UserSeq: 4}}
	attachment := agentsdk.ConversationContentBlock{Type: "image", Image: &agentsdk.ConversationImageReference{ConversationID: "conversation", AttachmentID: "attachment", Filename: "chart.png", ContentType: "image/png", Bytes: 3, SHA256: "abc", Revision: 1, Data: []byte{1, 2, 3}}}
	history, err := conversationHistoryContextMessage(claim, []agentsdk.ConversationMessage{{ID: "message-1", ConversationID: "conversation", Seq: 1, Role: "user", Content: "inspect chart", ContentBlocks: []agentsdk.ConversationContentBlock{attachment}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	memory, err := conversationContextObjectMessage(conversationContextObjectSpec{
		Authority: authority, ConversationID: "conversation", IDPrefix: "memory", Kind: agentharness.ContextKindData,
		Trust: agentharness.ContextTrustUntrustedData, OriginClass: agentharness.ContextOriginExternalData,
		Locator: "memory-snapshot:one", Revision: "memory-v1", Payload: map[string]any{"context_type": "memory_snapshot", "items": []string{"preference"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := conversationPeerInboxContextMessage(claim, []conversationPeerInboxContextItem{{SenderClass: "peer_agent", Message: agentsdk.ConversationAgentMessage{ID: "peer-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	definition := agentsdk.ConversationContextSourceDefinition{
		Key: "product.current", Kind: agentsdk.ConversationContextKindBusinessRecord, Scope: agentsdk.ConversationContextScopeConversation,
		Refresh: agentsdk.ConversationContextRefreshStep, Trust: agentsdk.ConversationContextTrustData, Order: 5, MaxBytes: 4096,
	}
	request := agentsdk.ConversationContextSourceRequest{Authority: authority, ConversationID: "conversation", RunID: "run", Purpose: "step", Step: 1}
	productContent, err := conversationContextSourceMessage(definition, agentsdk.ConversationContextSourceContent{Version: "record-v1", Content: "quarter=Q3", UpdatedAt: time.Unix(1, 0).UTC()}, request)
	if err != nil {
		t.Fatal(err)
	}
	manifest := &agentsdk.ConversationContextManifest{Version: 1, Sources: []agentsdk.ConversationContextSourceReference{{Key: definition.Key, Refresh: definition.Refresh, Order: definition.Order}}}
	messages := []conversationContextMessageView{
		{role: history.Role, content: history.Content},
		{role: memory.Role, content: memory.Content},
		{role: peer.Role, content: peer.Content},
		{role: agentharness.ContextDataRole, content: productContent, contextSourceKey: definition.Key},
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ContextBytes: 64 * 1024}}})
	build, err := service.buildConversationContextContributions(messages, manifest, 64*1024, 100)
	if err != nil {
		t.Fatal(err)
	}
	fragments := build.Bundle().Fragments()
	if len(fragments) != 4 || len(build.Contributors()) != 4 || len(build.Omitted()) != 0 {
		t.Fatalf("fragments=%d contributors=%d omitted=%v", len(fragments), len(build.Contributors()), build.Omitted())
	}
	if len(history.ContentBlocks) != 2 || history.ContentBlocks[1].Image == nil || len(history.ContentBlocks[1].Image.Data) != 3 {
		t.Fatal("attachment provider bytes were not kept with the history fragment")
	}
	if err = admitConversationContextBuild(build, "authorization-epoch-1", 100); err != nil {
		t.Fatal(err)
	}
	if err = admitConversationContextBuild(build, "", 100); !errors.Is(err, agentharness.ErrContextAdmissionStale) {
		t.Fatalf("contributor output bypassed the current authorization epoch: %v", err)
	}
}

func TestConversationContextContributorKeySeparatesDifferentPoliciesWithOneLocatorPrefix(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	tool, err := conversationContextObjectMessage(conversationContextObjectSpec{
		Authority: authority, ConversationID: "conversation", IDPrefix: "tool-output", Kind: agentharness.ContextKindData,
		Trust: agentharness.ContextTrustUntrustedData, OriginClass: agentharness.ContextOriginToolOutput,
		Locator: "tool-result:first", Revision: "v1", Payload: map[string]any{"value": "first"},
	})
	if err != nil {
		t.Fatal(err)
	}
	derived, err := conversationContextObjectMessage(conversationContextObjectSpec{
		Authority: authority, ConversationID: "conversation", IDPrefix: "derived-output", Kind: agentharness.ContextKindDerived,
		Trust: agentharness.ContextTrustUntrustedData, OriginClass: agentharness.ContextOriginDerivedData,
		Locator: "tool-result:second", Revision: "v1", Payload: map[string]any{"value": "second"},
	})
	if err != nil {
		t.Fatal(err)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ContextBytes: 64 * 1024}}})
	build, err := service.buildConversationContextContributions([]conversationContextMessageView{
		{role: tool.Role, content: tool.Content},
		{role: derived.Role, content: derived.Content},
	}, nil, 64*1024, 100)
	if err != nil {
		t.Fatal(err)
	}
	contributors := build.Contributors()
	if len(contributors) != 2 || contributors[0].Key() == contributors[1].Key() {
		t.Fatalf("contributors=%+v", contributors)
	}
}
