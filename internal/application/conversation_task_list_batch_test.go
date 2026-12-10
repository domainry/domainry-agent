package application

import (
	"context"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationTaskListBatchRepository struct {
	*collaborationAuthorizationListRepository
	persistence.ConversationHistoryRepository
	persistence.ConversationArtifactRepository
	runs                map[string]agentsdk.ConversationRun
	messages            map[string]agentsdk.ConversationMessage
	runBatchCalls       int
	runBatchItems       int
	runSingleCalls      int
	messageBatchCalls   int
	messageBatchItems   int
	messageSingleCalls  int
	workBatchCalls      int
	workBatchItems      int
	artifactBatchCalls  int
	artifactBatchItems  int
	artifactSingleCalls int
}

func (repo *conversationTaskListBatchRepository) ConversationSourceSnapshots(_ context.Context, queries []dataaccess.ConversationSourceSnapshotQuery) ([]dataaccess.ConversationSourceSnapshotResult, error) {
	repo.runBatchCalls++
	repo.runBatchItems += len(queries)
	results := make([]dataaccess.ConversationSourceSnapshotResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationSourceSnapshotResult{Query: query, Snapshot: persistence.ConversationSourceSnapshot{Run: repo.runs[query.Reference.RunID]}}
	}
	return results, nil
}

func (repo *conversationTaskListBatchRepository) Run(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	repo.runSingleCalls++
	return agentsdk.ConversationRun{}, fmt.Errorf("singular Conversation Run read must not be used by Task list")
}

func (repo *conversationTaskListBatchRepository) ConversationHistoryMessages(_ context.Context, queries []dataaccess.ConversationHistoryMessageQuery) ([]dataaccess.ConversationHistoryMessageResult, error) {
	repo.messageBatchCalls++
	repo.messageBatchItems += len(queries)
	results := make([]dataaccess.ConversationHistoryMessageResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationHistoryMessageResult{Query: query, Message: repo.messages[query.MessageID]}
	}
	return results, nil
}

func (repo *conversationTaskListBatchRepository) HistoryMessage(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationMessage, error) {
	repo.messageSingleCalls++
	return agentsdk.ConversationMessage{}, fmt.Errorf("singular Conversation History message read must not be used by Task list")
}

func (repo *conversationTaskListBatchRepository) ConversationTaskWorkBatch(_ context.Context, queries []dataaccess.ConversationTaskWorkQuery) ([]dataaccess.ConversationTaskWorkResult, error) {
	repo.workBatchCalls++
	repo.workBatchItems += len(queries)
	results := make([]dataaccess.ConversationTaskWorkResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationTaskWorkResult{Query: query, Work: agentsdk.ConversationTaskWorkSummary{}}
	}
	return results, nil
}

func (repo *conversationTaskListBatchRepository) Artifacts(context.Context, agentsdk.ConversationArtifactQuery, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactPage, error) {
	repo.artifactSingleCalls++
	return agentsdk.ConversationArtifactPage{Items: []agentsdk.ConversationArtifact{}, Complete: true}, nil
}

func (repo *conversationTaskListBatchRepository) ConversationTaskArtifacts(_ context.Context, queries []dataaccess.ConversationTaskArtifactQuery) ([]dataaccess.ConversationTaskArtifactResult, error) {
	repo.artifactBatchCalls++
	repo.artifactBatchItems += len(queries)
	results := make([]dataaccess.ConversationTaskArtifactResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationTaskArtifactResult{Query: query, Items: []agentsdk.ConversationArtifact{}, Complete: true}
	}
	return results, nil
}

func (repo *conversationTaskListBatchRepository) ConversationArtifactRecords(_ context.Context, queries []dataaccess.ConversationArtifactRecordQuery, _ agentsdk.ConversationAuthority) ([]dataaccess.ConversationArtifactRecordResult, error) {
	results := make([]dataaccess.ConversationArtifactRecordResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationArtifactRecordResult{Query: query}
	}
	return results, nil
}

type conversationTaskListArtifactPolicy struct{}

func (conversationTaskListArtifactPolicy) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true}, nil
}

func (conversationTaskListArtifactPolicy) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	decisions := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range decisions {
		decisions[index] = agentsdk.ConversationToolAuthorization{Granted: true}
	}
	return decisions, nil, nil
}

func TestConversationTaskListBatchesRunAndResultReads(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("tasks_%d", count), func(t *testing.T) {
			assertConversationTaskListBatchWidth(t, count)
		})
	}
}

func assertConversationTaskListBatchWidth(t *testing.T, count int) {
	t.Helper()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	policy := &collaborationAuthorizationBatchProbe{itemErrorAt: -1}
	base := &collaborationAuthorizationListRepository{items: make([]agentsdk.ConversationDelegation, count), tasks: make([]agentsdk.ConversationTask, count)}
	repository := &conversationTaskListBatchRepository{collaborationAuthorizationListRepository: base, runs: map[string]agentsdk.ConversationRun{}, messages: map[string]agentsdk.ConversationMessage{}}
	for index := 0; index < count; index++ {
		delegationID := fmt.Sprintf("delegation-batch-%02d", index)
		taskID := fmt.Sprintf("task-batch-%02d", index)
		conversationID := fmt.Sprintf("execution-batch-%02d", index)
		runID := fmt.Sprintf("run-batch-%02d", index)
		messageID := fmt.Sprintf("message-batch-%02d", index)
		base.items[index] = agentsdk.ConversationDelegation{ID: delegationID, RootConversationID: "root-batch", OwnerUserID: authority.UserID, TaskID: taskID, ConversationID: conversationID, Status: "accepted", Revision: 1, AgreementRevision: 1}
		base.tasks[index] = agentsdk.ConversationTask{
			ID: taskID, DelegationID: delegationID, ExecutionConversationID: conversationID, ExecutionRunID: runID, ResultMessageID: messageID,
			Status: agentsdk.ConversationTaskStatusCompleted, Goal: "task", AgreementRevision: 1,
		}
		repository.runs[runID] = agentsdk.ConversationRun{ID: runID, ConversationID: conversationID, Status: "completed", BackgroundTask: &agentsdk.ConversationTaskExecution{TaskID: taskID}}
		repository.messages[messageID] = agentsdk.ConversationMessage{ID: messageID, ConversationID: conversationID, RunID: runID, Role: "assistant", BackgroundTaskID: taskID, Content: "done"}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo: repository,
		options: ConversationOptions{
			CollaborationAuthorizer: policy,
			PersonalAuthorizer:      conversationTaskListArtifactPolicy{},
		}},
	})
	page, err := service.ConversationTasks(t.Context(), agentsdk.ConversationTaskQuery{}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != count {
		t.Fatalf("items=%d want=%d", len(page.Items), count)
	}
	if repository.runBatchCalls != 1 || repository.runBatchItems != count || repository.runSingleCalls != 0 {
		t.Fatalf("Run reads batch_calls=%d batch_items=%d singular_calls=%d", repository.runBatchCalls, repository.runBatchItems, repository.runSingleCalls)
	}
	if repository.messageBatchCalls != 1 || repository.messageBatchItems != count || repository.messageSingleCalls != 0 {
		t.Fatalf("result reads batch_calls=%d batch_items=%d singular_calls=%d", repository.messageBatchCalls, repository.messageBatchItems, repository.messageSingleCalls)
	}
	if repository.workBatchCalls != 1 || repository.workBatchItems != count {
		t.Fatalf("work reads batch_calls=%d batch_items=%d", repository.workBatchCalls, repository.workBatchItems)
	}
	if repository.artifactBatchCalls != 1 || repository.artifactBatchItems != count || repository.artifactSingleCalls != 0 {
		t.Fatalf("Artifact reads batch_calls=%d batch_items=%d singular_calls=%d", repository.artifactBatchCalls, repository.artifactBatchItems, repository.artifactSingleCalls)
	}
}
