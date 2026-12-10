package application

import (
	"context"
	"errors"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationHistoryMessageBatchProbe struct {
	calls int
}

func (probe *conversationHistoryMessageBatchProbe) ConversationHistoryMessages(_ context.Context, queries []dataaccess.ConversationHistoryMessageQuery) ([]dataaccess.ConversationHistoryMessageResult, error) {
	probe.calls++
	results := make([]dataaccess.ConversationHistoryMessageResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationHistoryMessageResult{
			Query: query,
			Message: agentsdk.ConversationMessage{
				ID: query.MessageID, ConversationID: query.ConversationID, Role: "assistant",
			},
		}
	}
	return results, nil
}

func TestConversationHistoryMessageBatchLoadsOneHundredMessagesOnce(t *testing.T) {
	probe := &conversationHistoryMessageBatchProbe{}
	queries := make([]dataaccess.ConversationHistoryMessageQuery, 100)
	for index := range queries {
		queries[index] = dataaccess.ConversationHistoryMessageQuery{
			ConversationID: "conversation", MessageID: fmt.Sprintf("message-%03d", index),
		}
	}
	messages, err := newConversationHistoryMessageBatch(probe).Load(t.Context(), queries)
	if err != nil || len(messages) != len(queries) || probe.calls != 1 {
		t.Fatalf("messages=%d calls=%d err=%v", len(messages), probe.calls, err)
	}
}

type conversationTaskCompletionBatchProbe struct {
	calls int
}

func (probe *conversationTaskCompletionBatchProbe) ConversationTaskCompletions(_ context.Context, queries []dataaccess.ConversationTaskCompletionQuery) ([]dataaccess.ConversationTaskCompletionResult, error) {
	probe.calls++
	results := make([]dataaccess.ConversationTaskCompletionResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationTaskCompletionResult{
			Query: query, Completion: agentsdk.ConversationTaskCompletionRecord{Revision: query.Revision},
		}
	}
	return results, nil
}

func TestConversationTaskCompletionBatchLoadsOneHundredRevisionsOnce(t *testing.T) {
	probe := &conversationTaskCompletionBatchProbe{}
	queries := make([]dataaccess.ConversationTaskCompletionQuery, 100)
	for index := range queries {
		queries[index] = dataaccess.ConversationTaskCompletionQuery{TaskID: fmt.Sprintf("task-%03d", index), Revision: int64(index + 1)}
	}
	completions, err := newConversationTaskCompletionBatch(probe).Load(t.Context(), queries)
	if err != nil || len(completions) != len(queries) || probe.calls != 1 {
		t.Fatalf("completions=%d calls=%d err=%v", len(completions), probe.calls, err)
	}
}

type conversationTaskArtifactBatchPolicy struct {
	batchCalls  int
	singleCalls int
}

func (policy *conversationTaskArtifactBatchPolicy) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	policy.singleCalls++
	return agentsdk.ConversationToolAuthorization{}, errors.New("single Artifact authorization must not be used")
}

func (policy *conversationTaskArtifactBatchPolicy) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	policy.batchCalls++
	decisions := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range decisions {
		decisions[index] = agentsdk.ConversationToolAuthorization{Granted: true}
	}
	return decisions, nil, nil
}

func TestConversationTaskArtifactBatchAuthorizesAndReadsOneHundredOnce(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	repository := &artifactPageBatchRepository{records: map[dataaccess.ConversationArtifactRecordQuery]persistence.ConversationArtifactRecord{}}
	items := make([]agentsdk.ConversationArtifact, 100)
	for index := range items {
		items[index] = agentsdk.ConversationArtifact{ID: fmt.Sprintf("artifact-%03d", index), Version: 1}
		query := dataaccess.ConversationArtifactRecordQuery{ArtifactID: items[index].ID, Version: items[index].Version}
		repository.records[query] = persistence.ConversationArtifactRecord{Artifact: items[index], Sources: &agentsdk.ConversationSources{Version: 1}}
	}
	policy := &conversationTaskArtifactBatchPolicy{}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo:    repository,
		options: ConversationOptions{PersonalAuthorizer: policy}},
	})
	records, err := newConversationTaskArtifactBatch(conversationDependenciesForTest(service), service.repositoryCapabilities().content, service.options, authority).Load(t.Context(), items)
	if err != nil || len(records) != len(items) {
		t.Fatalf("records=%d err=%v", len(records), err)
	}
	if policy.batchCalls != 1 || policy.singleCalls != 0 || repository.batchCalls != 1 || repository.singleReads != 0 {
		t.Fatalf("authorization batch=%d single=%d repository batch=%d single=%d", policy.batchCalls, policy.singleCalls, repository.batchCalls, repository.singleReads)
	}
}
