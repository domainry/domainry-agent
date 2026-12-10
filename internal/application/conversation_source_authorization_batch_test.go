package application

import (
	"context"
	"errors"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

type sourceAuthorizationBatchProbe struct {
	calls  int
	widths []int
}

func (probe *sourceAuthorizationBatchProbe) AuthorizeConversationSourceRecords(_ context.Context, ids []string, requests []agentsdk.ConversationToolRequest, results []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	probe.calls++
	probe.widths = append(probe.widths, len(ids))
	if len(ids) != len(requests) || len(ids) != len(results) {
		return nil, nil, nil, nil, errors.New("misaligned source authorization batch")
	}
	available := make([]bool, len(ids))
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(ids))
	itemErrors := make([]error, len(ids))
	for index := range ids {
		available[index] = true
		authorizations[index].Granted = true
	}
	return append([]string(nil), ids...), available, authorizations, itemErrors, nil
}

func TestStoredProductSourceAuthorizationUsesOneBatchForOneTenAndOneHundredRecords(t *testing.T) {
	for _, width := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("width_%d", width), func(t *testing.T) {
			probe := &sourceAuthorizationBatchProbe{}
			authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "role"}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{SourceAuthorizationBatcher: probe, ExternalCallTimeout: 5_000_000_000}}})
			audit := service.sourceAudit(authority, "consumer")
			owner := agentsdk.ConversationRunReference{ConversationID: "source", RunID: "source-run"}
			definition := agentsdk.ConversationToolDefinition{Key: "crm_read", Version: "1", ActionKey: "crm.read", Effect: "read", TimeoutMillis: 1000}
			records := make([]persistence.ConversationToolExecution, width)
			for index := range records {
				records[index] = persistence.ConversationToolExecution{
					State: "completed", Step: index, Definition: definition,
					Call:   agentsdk.ConversationToolCall{ID: fmt.Sprintf("call-%03d", index), Name: definition.Key, Arguments: fmt.Sprintf(`{"id":%d}`, index)},
					Result: &agentsdk.ConversationToolResult{Status: "completed", Content: []byte(fmt.Sprintf(`{"id":%d}`, index))},
				}
			}
			if err := audit.preauthorizeProductRecords(t.Context(), owner, records); err != nil {
				t.Fatal(err)
			}
			for _, record := range records {
				request, result, ok := audit.productRecordRequest(owner, record)
				if !ok {
					t.Fatal("product record was not classified for current authorization")
				}
				if err := audit.authorizeProductRecord(t.Context(), request, result); err != nil {
					t.Fatal(err)
				}
			}
			if probe.calls != 1 || len(probe.widths) != 1 || probe.widths[0] != width {
				t.Fatalf("calls=%d widths=%v want one batch of %d", probe.calls, probe.widths, width)
			}
		})
	}
}
