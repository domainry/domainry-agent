package application

import (
	"context"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationRecordBatchProbe struct {
	batchCalls int
	batchItems int
}

func (probe *conversationRecordBatchProbe) ConversationRecords(_ context.Context, queries []dataaccess.ConversationRecordQuery) ([]dataaccess.ConversationRecordResult, error) {
	probe.batchCalls++
	probe.batchItems += len(queries)
	results := make([]dataaccess.ConversationRecordResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationRecordResult{Query: query, Conversation: sdk.Conversation{ID: query.ConversationID}}
	}
	return results, nil
}

func TestConversationRecordBatchLoadsOneHundredRecords(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	probe := &conversationRecordBatchProbe{}
	queries := make([]dataaccess.ConversationRecordQuery, 100)
	for index := range queries {
		queries[index] = dataaccess.ConversationRecordQuery{ConversationID: fmt.Sprintf("conversation-%03d", index), Authority: authority}
	}
	records, err := newConversationRecordBatch(probe).Load(t.Context(), queries)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != len(queries) || probe.batchCalls != 1 || probe.batchItems != len(queries) {
		t.Fatalf("records=%d batch_calls=%d batch_items=%d", len(records), probe.batchCalls, probe.batchItems)
	}
}
