package application

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type executionWrapperBatchRepository struct {
	*compactingReceiptRepository
	runCalls int
}

func (r *executionWrapperBatchRepository) Get(_ context.Context, conversationID string, authority sdk.ConversationAuthority) (sdk.Conversation, error) {
	if authority != r.a || conversationID != "conversation" {
		return sdk.Conversation{}, conversationFailure("not_found", "conversation_not_found")
	}
	return sdk.Conversation{ID: conversationID, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID}, nil
}

func (r *executionWrapperBatchRepository) ConversationRecords(_ context.Context, queries []dataaccess.ConversationRecordQuery) ([]dataaccess.ConversationRecordResult, error) {
	results := make([]dataaccess.ConversationRecordResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
		if query.Authority != r.a || query.ConversationID != "conversation" {
			results[index].Err = conversationFailure("not_found", "conversation_not_found")
			continue
		}
		results[index].Conversation = sdk.Conversation{ID: query.ConversationID, RuntimeID: query.Authority.RuntimeID, TenantID: query.Authority.TenantID, UserID: query.Authority.UserID}
	}
	return results, nil
}

func (r *executionWrapperBatchRepository) Run(_ context.Context, conversationID, runID string, authority sdk.ConversationAuthority) (sdk.ConversationRun, error) {
	r.runCalls++
	if authority != r.a || conversationID != "conversation" || runID != "run" {
		return sdk.ConversationRun{}, conversationFailure("not_found", "run_not_found")
	}
	return sdk.ConversationRun{ID: runID, ConversationID: conversationID}, nil
}

func executionWrapperBatchFixture(count int) (*executionWrapperBatchRepository, sdk.ConversationAuthority, sdk.ConversationExecutionReadResult) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	base := &compactingReceiptRepository{a: authority, records: make(map[string]persistence.ConversationToolExecution, count)}
	page := sdk.ConversationExecutionReadResult{ConversationID: "conversation", RunID: "run", Items: make([]sdk.ConversationExecutionEntry, count), Complete: true}
	definition, _ := personalResultReadDefinition("calculate")
	for index := range count {
		callID := fmt.Sprintf("call-%03d", index)
		record := persistence.ConversationToolExecution{
			State:      "started",
			Step:       index,
			Call:       sdk.ConversationToolCall{ID: callID, Name: "calculate"},
			Definition: definition,
		}
		base.records[fmt.Sprintf("conversation\x00run\x00%d\x00%s", index, callID)] = record
		page.Items[index] = conversationExecutionEntry(page.ConversationID, page.RunID, record)
	}
	return &executionWrapperBatchRepository{compactingReceiptRepository: base}, authority, page
}

func TestExecutionReadSourceWrapperLoadsExactCallsInOneBatch(t *testing.T) {
	repo, authority, page := executionWrapperBatchFixture(5)
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repo}})
	definition, _ := historyResultReadDefinition("execution_read")
	content, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	record := persistence.ConversationToolExecution{
		State:      "completed",
		Definition: definition,
		Call:       sdk.ConversationToolCall{ID: "wrapper", Name: "execution_read"},
		Result:     &sdk.ConversationToolResult{Status: "completed", Content: content},
	}
	audit := service.sourceAudit(authority, page.ConversationID)
	if _, err = audit.recordCurrent(t.Context(), sdk.ConversationRunReference{ConversationID: "consumer", RunID: "consumer-run"}, record); err != nil {
		t.Fatal(err)
	}
	if repo.batchCalls != 1 || repo.batchItems != len(page.Items) || repo.singleCalls != 0 {
		t.Fatalf("execution wrapper reads batch=%d items=%d single=%d", repo.batchCalls, repo.batchItems, repo.singleCalls)
	}
}

func TestExecutionReadDependencyReauthorizationLoadsExactCallsInOneBatch(t *testing.T) {
	repo, authority, page := executionWrapperBatchFixture(5)
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repo}})
	content, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	arguments, err := json.Marshal(sdk.ConversationExecutionRead{ConversationID: page.ConversationID, RunID: page.RunID})
	if err != nil {
		t.Fatal(err)
	}
	record := persistence.ConversationToolExecution{
		State:  "completed",
		Call:   sdk.ConversationToolCall{ID: "wrapper", Name: "execution_read", Arguments: string(arguments)},
		Result: &sdk.ConversationToolResult{Status: "completed", Content: content},
	}
	if err = service.reauthorizeReadDependencies(t.Context(), sdk.ConversationRunReference{ConversationID: "consumer", RunID: "consumer-run"}, record, authority, map[string]conversationCompiledTool{}, map[string]bool{}, page.ConversationID); err != nil {
		t.Fatal(err)
	}
	if repo.runCalls != 1 || repo.batchCalls != 1 || repo.batchItems != len(page.Items) || repo.singleCalls != 0 {
		t.Fatalf("execution dependency reads run=%d batch=%d items=%d single=%d", repo.runCalls, repo.batchCalls, repo.batchItems, repo.singleCalls)
	}
}

func TestDeliveredExecutionReadLoadsExactCallsInOneBatch(t *testing.T) {
	repo, authority, page := executionWrapperBatchFixture(5)
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo: repo,
		options: ConversationOptions{
			CollaborationAuthorizer: fixedCollaborationTestPolicy{"execution_read"},
			ToolHost:                catalogOnlyHost{definitions: agentPersonalConversationTools()},
		}},
	})
	content, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	arguments, err := json.Marshal(sdk.ConversationExecutionRead{ConversationID: page.ConversationID, RunID: page.RunID})
	if err != nil {
		t.Fatal(err)
	}
	record := persistence.ConversationToolExecution{
		State:  "completed",
		Step:   6,
		Call:   sdk.ConversationToolCall{ID: "wrapper", Name: "execution_read", Arguments: string(arguments)},
		Result: &sdk.ConversationToolResult{Status: "completed", Content: content},
	}
	audit := service.sourceAudit(authority, page.ConversationID)
	if _, err = audit.readDeliveredExecution(t.Context(), sdk.ConversationRunReference{ConversationID: "consumer", RunID: "consumer-run"}, record); err != nil {
		t.Fatal(err)
	}
	if repo.runCalls != 1 || repo.batchCalls != 1 || repo.batchItems != len(page.Items) || repo.singleCalls != 0 {
		t.Fatalf("delivered execution reads run=%d batch=%d items=%d single=%d", repo.runCalls, repo.batchCalls, repo.batchItems, repo.singleCalls)
	}
}
