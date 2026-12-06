package application

import (
	"context"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationTaskBatchProbe struct {
	persistence.ConversationRepository
	persistence.ConversationTaskReadRepository
	batchCalls, batchItems, singleCalls int
}

func (probe *conversationTaskBatchProbe) ConversationTask(context.Context, string, sdk.ConversationAuthority) (sdk.ConversationTask, error) {
	probe.singleCalls++
	return sdk.ConversationTask{}, fmt.Errorf("single Conversation Task read must not be used")
}

func (probe *conversationTaskBatchProbe) ConversationTaskBatch(_ context.Context, queries []dataaccess.ConversationTaskQuery) ([]dataaccess.ConversationTaskResult, error) {
	probe.batchCalls++
	probe.batchItems += len(queries)
	results := make([]dataaccess.ConversationTaskResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationTaskResult{Query: query, Task: sdk.ConversationTask{ID: query.TaskID}}
	}
	return results, nil
}

func TestConversationTaskBatchLoadsOneHundredTasksWithoutPointReads(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	probe := &conversationTaskBatchProbe{}
	queries := make([]dataaccess.ConversationTaskQuery, 100)
	for index := range queries {
		queries[index] = dataaccess.ConversationTaskQuery{TaskID: fmt.Sprintf("task-%03d", index), Authority: authority}
	}
	tasks, err := newConversationTaskBatch(probe).Load(t.Context(), queries)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != len(queries) || probe.batchCalls != 1 || probe.batchItems != len(queries) || probe.singleCalls != 0 {
		t.Fatalf("tasks=%d batch_calls=%d batch_items=%d single_calls=%d", len(tasks), probe.batchCalls, probe.batchItems, probe.singleCalls)
	}
}
