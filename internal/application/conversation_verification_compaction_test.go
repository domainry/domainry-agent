package application

import (
	"context"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type compactingReceiptRepository struct {
	privatePeerSources
	persistence.ConversationExecutionReadRepository
	a                                   sdk.ConversationAuthority
	snapshots                           []sdk.ConversationRunReference
	records                             map[string]persistence.ConversationToolExecution
	batchCalls, batchItems, singleCalls int
}

func (r *compactingReceiptRepository) ConversationSourceSnapshot(_ context.Context, ref sdk.ConversationRunReference, a sdk.ConversationAuthority) (persistence.ConversationSourceSnapshot, error) {
	if a != r.a {
		return persistence.ConversationSourceSnapshot{}, conversationFailure("forbidden", "source_read_forbidden")
	}
	r.snapshots = append(r.snapshots, ref)
	return persistence.ConversationSourceSnapshot{Authority: a, Run: sdk.ConversationRun{ID: ref.RunID, ConversationID: ref.ConversationID}}, nil
}

func (r *compactingReceiptRepository) ReadExecutionCall(_ context.Context, conversationID, runID string, step int, callID string, a sdk.ConversationAuthority) (persistence.ConversationToolExecution, error) {
	r.singleCalls++
	if a != r.a {
		return persistence.ConversationToolExecution{}, conversationFailure("forbidden", "execution_read_forbidden")
	}
	record, ok := r.records[fmt.Sprintf("%s\x00%s\x00%d\x00%s", conversationID, runID, step, callID)]
	if !ok {
		return persistence.ConversationToolExecution{}, conversationFailure("not_found", "execution_call_not_found")
	}
	return record, nil
}

func (r *compactingReceiptRepository) ConversationExecutionCalls(_ context.Context, queries []dataaccess.ConversationExecutionCallQuery) ([]dataaccess.ConversationExecutionCallResult, error) {
	r.batchCalls++
	r.batchItems += len(queries)
	results := make([]dataaccess.ConversationExecutionCallResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
		if query.Authority != r.a {
			results[index].Err = conversationFailure("forbidden", "execution_read_forbidden")
			continue
		}
		record, ok := r.records[fmt.Sprintf("%s\x00%s\x00%d\x00%s", query.ConversationID, query.RunID, query.Step, query.CallID)]
		if !ok {
			results[index].Err = conversationFailure("not_found", "execution_call_not_found")
			continue
		}
		results[index].Record = record
	}
	return results, nil
}

func TestCompletionReceiptsLoadsOneHundredCallsInOneBatch(t *testing.T) {
	a := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	repo := &compactingReceiptRepository{a: a, records: map[string]persistence.ConversationToolExecution{}}
	refs := make([]sdk.ConversationResultReference, 100)
	for index := range refs {
		callID := fmt.Sprintf("call-%03d", index)
		result := &sdk.ConversationToolResult{Status: "completed", Content: []byte(`{"ok":true}`)}
		repo.records[fmt.Sprintf("conversation\x00run\x00%d\x00%s", index, callID)] = persistence.ConversationToolExecution{
			State: "completed", Step: index, Call: sdk.ConversationToolCall{ID: callID}, Result: result,
		}
		refs[index] = sdk.ConversationResultReference{ConversationID: "conversation", RunID: "run", Step: index, CallID: callID, SHA256: mustConversationDigest(result)}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: a.RuntimeID, repo: repo}})
	if err := service.checkCompletionReceipts(t.Context(), refs, a, "conversation"); err != nil {
		t.Fatal(err)
	}
	if repo.batchCalls != 1 || repo.batchItems != len(refs) || repo.singleCalls != 0 {
		t.Fatalf("receipt batch calls=%d items=%d single=%d", repo.batchCalls, repo.batchItems, repo.singleCalls)
	}
	if len(repo.snapshots) != 1 || repo.snapshots[0].BeforeStep != 101 {
		t.Fatalf("source prefixes=%+v", repo.snapshots)
	}
}

func TestCompletionReceiptsAuditOnlyLargestPrefixPerRun(t *testing.T) {
	a := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	repo := &compactingReceiptRepository{a: a, records: map[string]persistence.ConversationToolExecution{}}
	refs := []sdk.ConversationResultReference{}
	for _, item := range []struct {
		conversationID string
		runID          string
		step           int
		callID         string
	}{
		{"conversation-a", "run-a", 0, "first"},
		{"conversation-a", "run-a", 1, "second"},
		{"conversation-b", "run-b", 2, "foreign"},
		{"conversation-a", "run-a", 4, "last"},
	} {
		result := &sdk.ConversationToolResult{Status: "completed", Content: []byte(`{"ok":true}`)}
		record := persistence.ConversationToolExecution{State: "completed", Step: item.step, Call: sdk.ConversationToolCall{ID: item.callID}, Result: result}
		repo.records[fmt.Sprintf("%s\x00%s\x00%d\x00%s", item.conversationID, item.runID, item.step, item.callID)] = record
		refs = append(refs, sdk.ConversationResultReference{ConversationID: item.conversationID, RunID: item.runID, Step: item.step, CallID: item.callID, SHA256: mustConversationDigest(result)})
	}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: a.RuntimeID, repo: repo}})
	if err := s.checkCompletionReceipts(t.Context(), refs, a, ""); err != nil {
		t.Fatal(err)
	}
	if repo.batchCalls != 1 || repo.singleCalls != 0 {
		t.Fatalf("receipt reads batch=%d single=%d", repo.batchCalls, repo.singleCalls)
	}
	want := []sdk.ConversationRunReference{
		{ConversationID: "conversation-a", RunID: "run-a", BeforeStep: 6},
		{ConversationID: "conversation-b", RunID: "run-b", BeforeStep: 4},
	}
	if len(repo.snapshots) != len(want) {
		t.Fatalf("audited %d prefixes, want %d: %+v", len(repo.snapshots), len(want), repo.snapshots)
	}
	for index := range want {
		if repo.snapshots[index] != want[index] {
			t.Fatalf("prefix %d = %+v, want %+v", index, repo.snapshots[index], want[index])
		}
	}
	repo.snapshots = nil
	brief := sdk.ConversationTaskBrief{CompletionConditions: []string{"first", "second", "foreign", "last"}}
	entries := make([]sdk.ConversationConditionAssessment, len(refs))
	for index, ref := range refs {
		entries[index] = sdk.ConversationConditionAssessment{Condition: index, Verdict: "met", Basis: "verified", Receipts: []sdk.ConversationResultReference{ref}}
	}
	if err := s.checkCompletionAssessments(t.Context(), brief, entries, a, ""); err != nil {
		t.Fatal(err)
	}
	if repo.batchCalls != 2 || repo.singleCalls != 0 {
		t.Fatalf("assessment receipt reads batch=%d single=%d", repo.batchCalls, repo.singleCalls)
	}
	if len(repo.snapshots) != len(want) {
		t.Fatalf("assessment groups audited %d prefixes, want %d: %+v", len(repo.snapshots), len(want), repo.snapshots)
	}
}
