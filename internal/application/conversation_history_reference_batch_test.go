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

type conversationHistoryReferenceBatchProbe struct {
	privatePeerSources
	messages            map[dataaccess.ConversationHistoryMessageQuery]agentsdk.ConversationMessage
	historyBatchCalls   int
	historyBatchItems   int
	historySingleCalls  int
	snapshotBatchCalls  int
	snapshotBatchItems  int
	snapshotSingleCalls int
	historyBatchErr     error
}

func (probe *conversationHistoryReferenceBatchProbe) SearchHistory(context.Context, agentsdk.ConversationHistorySearch, agentsdk.ConversationAuthority) (agentsdk.ConversationHistorySearchResult, error) {
	return agentsdk.ConversationHistorySearchResult{}, errors.New("history search is not part of reference resolution")
}

func (probe *conversationHistoryReferenceBatchProbe) HistoryMessage(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationMessage, error) {
	probe.historySingleCalls++
	return agentsdk.ConversationMessage{}, errors.New("single History Message read must not be used")
}

func (probe *conversationHistoryReferenceBatchProbe) ConversationHistoryMessages(_ context.Context, queries []dataaccess.ConversationHistoryMessageQuery) ([]dataaccess.ConversationHistoryMessageResult, error) {
	probe.historyBatchCalls++
	probe.historyBatchItems += len(queries)
	if probe.historyBatchErr != nil {
		return nil, probe.historyBatchErr
	}
	results := make([]dataaccess.ConversationHistoryMessageResult, len(queries))
	for index, query := range queries {
		message, exists := probe.messages[query]
		results[index] = dataaccess.ConversationHistoryMessageResult{Query: query, Message: message}
		if !exists {
			results[index].Err = conversationFailure("not_found", "message_not_found")
		}
	}
	return results, nil
}

func (probe *conversationHistoryReferenceBatchProbe) ConversationSourceSnapshot(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) (persistence.ConversationSourceSnapshot, error) {
	probe.snapshotSingleCalls++
	return persistence.ConversationSourceSnapshot{}, errors.New("single source snapshot read must not be used")
}

func (probe *conversationHistoryReferenceBatchProbe) ConversationSourceSnapshots(_ context.Context, queries []dataaccess.ConversationSourceSnapshotQuery) ([]dataaccess.ConversationSourceSnapshotResult, error) {
	probe.snapshotBatchCalls++
	probe.snapshotBatchItems += len(queries)
	results := make([]dataaccess.ConversationSourceSnapshotResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationSourceSnapshotResult{
			Query: query,
			Snapshot: persistence.ConversationSourceSnapshot{
				Authority: query.Authority,
				Run: agentsdk.ConversationRun{
					ID: query.Reference.RunID, ConversationID: query.Reference.ConversationID,
				},
			},
		}
	}
	return results, nil
}

func newConversationHistoryReferenceBatchFixture(count int) (*ConversationService, *conversationHistoryReferenceBatchProbe, agentsdk.ConversationAuthority, []conversationHistoryReference) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	probe := &conversationHistoryReferenceBatchProbe{messages: make(map[dataaccess.ConversationHistoryMessageQuery]agentsdk.ConversationMessage, count)}
	references := make([]conversationHistoryReference, count)
	for index := range references {
		conversationID := fmt.Sprintf("conversation-%03d", index)
		messageID := fmt.Sprintf("message-%03d", index)
		runID := fmt.Sprintf("run-%03d", index)
		query := dataaccess.ConversationHistoryMessageQuery{ConversationID: conversationID, MessageID: messageID, Authority: authority}
		probe.messages[query] = agentsdk.ConversationMessage{ID: messageID, ConversationID: conversationID, RunID: runID, Role: "assistant"}
		references[index] = conversationHistoryReference{conversationID: conversationID, messageID: messageID}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: probe, sourceSnapshots: probe}})
	return service, probe, authority, references
}

func TestConversationHistoryReferencesResolveMissingRunsWithConstantBatchCalls(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", count), func(t *testing.T) {
			service, probe, authority, references := newConversationHistoryReferenceBatchFixture(count)
			if _, err := service.sourceAudit(authority).historyReferences(t.Context(), references); err != nil {
				t.Fatal(err)
			}
			if probe.historyBatchCalls != 1 || probe.historyBatchItems != count || probe.historySingleCalls != 0 {
				t.Fatalf("History Message batch_calls=%d batch_items=%d single_calls=%d", probe.historyBatchCalls, probe.historyBatchItems, probe.historySingleCalls)
			}
			if probe.snapshotBatchCalls != 1 || probe.snapshotBatchItems != count || probe.snapshotSingleCalls != 0 {
				t.Fatalf("source snapshot batch_calls=%d batch_items=%d single_calls=%d", probe.snapshotBatchCalls, probe.snapshotBatchItems, probe.snapshotSingleCalls)
			}
		})
	}
}

func TestConversationHistoryReferencesReturnBatchFailure(t *testing.T) {
	service, probe, authority, references := newConversationHistoryReferenceBatchFixture(10)
	want := errors.New("history batch unavailable")
	probe.historyBatchErr = want
	if _, err := service.sourceAudit(authority).historyReferences(t.Context(), references); !errors.Is(err, want) {
		t.Fatalf("history reference batch error=%v want=%v", err, want)
	}
	if probe.historyBatchCalls != 1 || probe.historySingleCalls != 0 || probe.snapshotBatchCalls != 0 || probe.snapshotSingleCalls != 0 {
		t.Fatalf("unexpected reads after batch failure: history_batch=%d history_single=%d snapshot_batch=%d snapshot_single=%d", probe.historyBatchCalls, probe.historySingleCalls, probe.snapshotBatchCalls, probe.snapshotSingleCalls)
	}
}
