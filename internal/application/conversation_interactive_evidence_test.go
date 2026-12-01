package application

import (
	"encoding/json"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

func TestInteractiveEvidenceBindingUsesExactPersistedCitedBusinessRecord(t *testing.T) {
	recordID := "record-internal-204"
	citation := agentsdk.ConversationCitation{ID: "business-citation", Source: "runtime-business", Operation: "query_records", ObjectKey: "change_request", RecordID: recordID}
	evidence := agentsdk.ConversationBusinessEvidence{
		Version: 1, Source: "runtime-business", Operation: "query_records",
		Input: json.RawMessage(`{"object_key":"change_request"}`),
	}
	evidence.Data, _ = json.Marshal(agentsdk.ConversationBusinessRecordPage{
		ObjectKey: "change_request",
		Items: []agentsdk.ConversationBusinessRecord{{ID: recordID, Data: map[string]json.RawMessage{
			"reference":   json.RawMessage(`"CHG-204"`),
			"evidence_id": json.RawMessage(`"audit-204"`),
		}}},
	})
	content, _ := json.Marshal(evidence)
	executions := []persistence.ConversationToolExecution{{
		State: "completed",
		Result: &agentsdk.ConversationToolResult{Status: "completed", Content: content, Citations: []toolsdk.Citation{{
			ID: citation.ID, Source: citation.Source, Operation: citation.Operation, ObjectKey: citation.ObjectKey, RecordID: citation.RecordID,
		}}},
	}}
	binding := execution.InteractiveEvidenceBinding{
		TargetField: "evidence_ref", ObjectKey: "change_request",
		Parts: []execution.InteractiveEvidenceBindingPart{{Field: "reference"}, {Literal: "audit"}, {Field: "evidence_id"}},
	}
	value, found, err := interactiveEvidenceBindingValue(binding, citation, executions)
	if err != nil || !found || value != "change_request:CHG-204:audit:audit-204" {
		t.Fatalf("value=%q found=%t err=%v", value, found, err)
	}
	wrongCitation := citation
	wrongCitation.RecordID = "record-other"
	if _, found, err = interactiveEvidenceBindingValue(binding, wrongCitation, executions); err != nil || found {
		t.Fatalf("mismatched citation found=%t err=%v", found, err)
	}
}
