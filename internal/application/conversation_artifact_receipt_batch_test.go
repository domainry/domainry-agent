package application

import (
	"encoding/json"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func TestConversationArtifactReceiptBatchUsesConstantCollectionCalls(t *testing.T) {
	for _, count := range []int{1, 10, 50} {
		t.Run(fmt.Sprintf("items_%d", count), func(t *testing.T) {
			authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
			repository := &conversationPlanSourceBatchProbe{artifactRecords: make(map[dataaccess.ConversationArtifactRecordQuery]persistence.ConversationArtifactRecord, count)}
			items := make([]agentsdk.ConversationArtifact, count)
			for index := range items {
				items[index] = agentsdk.ConversationArtifact{ID: fmt.Sprintf("artifact-%03d", index), Version: int64(index + 1), SHA256: mustConversationDigest(index)}
				query := dataaccess.ConversationArtifactRecordQuery{ArtifactID: items[index].ID, Version: items[index].Version}
				repository.artifactRecords[query] = persistence.ConversationArtifactRecord{Artifact: items[index], Sources: &agentsdk.ConversationSources{Version: 1}}
			}
			policy := &conversationTaskArtifactBatchPolicy{}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, options: ConversationOptions{PersonalAuthorizer: policy}}})
			if _, err := newConversationArtifactReceiptBatch(conversationDependenciesForTest(service), service.repositoryCapabilities().content, service.options, service.sourceAudit(authority), authority).Authorize(t.Context(), items); err != nil {
				t.Fatal(err)
			}
			if repository.artifactBatchCalls != 1 || repository.artifactBatchItems != count || repository.artifactSingleCalls != 0 {
				t.Fatalf("Artifact batch_calls=%d batch_items=%d single_calls=%d", repository.artifactBatchCalls, repository.artifactBatchItems, repository.artifactSingleCalls)
			}
			if policy.batchCalls != 1 || policy.singleCalls != 0 {
				t.Fatalf("authorization batch_calls=%d single_calls=%d", policy.batchCalls, policy.singleCalls)
			}
		})
	}
}

func TestArtifactListReceiptUsesOneItemAuthorizationAndReadBatch(t *testing.T) {
	const count = 50
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	repository := &conversationPlanSourceBatchProbe{artifactRecords: make(map[dataaccess.ConversationArtifactRecordQuery]persistence.ConversationArtifactRecord, count)}
	items := make([]agentsdk.ConversationArtifact, count)
	for index := range items {
		items[index] = agentsdk.ConversationArtifact{ID: fmt.Sprintf("artifact-%03d", index), Version: int64(index + 1), SHA256: mustConversationDigest(index)}
		query := dataaccess.ConversationArtifactRecordQuery{ArtifactID: items[index].ID, Version: items[index].Version}
		repository.artifactRecords[query] = persistence.ConversationArtifactRecord{Artifact: items[index], Sources: &agentsdk.ConversationSources{Version: 1}}
	}
	policy := &deliveryArtifactPolicy{denied: map[string]bool{}, disabled: map[string]bool{}}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, options: ConversationOptions{PersonalAuthorizer: policy}}})
	definition, _ := artifactTool("artifact_list")
	content, err := json.Marshal(agentsdk.ConversationArtifactPage{Items: items, Complete: true})
	if err != nil {
		t.Fatal(err)
	}
	record := persistence.ConversationToolExecution{
		State: "completed", Definition: definition,
		Call:   agentsdk.ConversationToolCall{ID: "list", Name: definition.Key, Arguments: `{}`},
		Result: &agentsdk.ConversationToolResult{Status: "completed", Content: content},
	}
	owner := agentsdk.ConversationRunReference{ConversationID: "conversation", RunID: "run"}
	if _, err = service.sourceAudit(authority).artifactToolRecord(t.Context(), owner, record); err != nil {
		t.Fatal(err)
	}
	if repository.artifactBatchCalls != 1 || repository.artifactBatchItems != count || repository.artifactSingleCalls != 0 {
		t.Fatalf("Artifact batch_calls=%d batch_items=%d single_calls=%d", repository.artifactBatchCalls, repository.artifactBatchItems, repository.artifactSingleCalls)
	}
	if policy.singleCalls != 1 || policy.batchCalls != 1 || len(policy.requests) != count+1 {
		t.Fatalf("authorization single_calls=%d batch_calls=%d requests=%d", policy.singleCalls, policy.batchCalls, len(policy.requests))
	}
}
