package application

import (
	"context"
	"encoding/json"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

type interactiveEvidenceHistoryRepository struct {
	persistence.ConversationRepository
	records            []persistence.ConversationToolExecution
	batchCalls, before int
}

func (r *interactiveEvidenceHistoryRepository) ExecutionHistory(_ context.Context, _ persistence.ConversationClaim, before int) ([]persistence.ConversationExecutionStep, []persistence.ConversationToolExecution, []int, error) {
	r.batchCalls++
	r.before = before
	steps := make([]persistence.ConversationExecutionStep, before)
	for index := range steps {
		steps[index].Number = index
	}
	return steps, append([]persistence.ConversationToolExecution(nil), r.records...), nil, nil
}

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

func TestInteractiveEvidenceLoadsAllPriorToolsInOneHistoryBatch(t *testing.T) {
	citation := agentsdk.ConversationCitation{ID: "business-citation", Source: "runtime-business", Operation: "query_records", ObjectKey: "change_request", RecordID: "record-204"}
	evidence := agentsdk.ConversationBusinessEvidence{
		Version: 1, Source: citation.Source, Operation: citation.Operation,
		Input: json.RawMessage(`{"object_key":"change_request"}`),
	}
	evidence.Data, _ = json.Marshal(agentsdk.ConversationBusinessRecordPage{
		ObjectKey: citation.ObjectKey,
		Items: []agentsdk.ConversationBusinessRecord{{ID: citation.RecordID, Data: map[string]json.RawMessage{
			"reference": json.RawMessage(`"CHG-204"`),
		}}},
	})
	content, _ := json.Marshal(evidence)
	repo := &interactiveEvidenceHistoryRepository{records: []persistence.ConversationToolExecution{{
		Step: 99, State: "completed",
		Result: &agentsdk.ConversationToolResult{Status: "completed", Content: content, Citations: []toolsdk.Citation{{
			ID: citation.ID, Source: citation.Source, Operation: citation.Operation, ObjectKey: citation.ObjectKey, RecordID: citation.RecordID,
		}}},
	}}}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo}})
	run := agentsdk.ConversationRun{
		Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{
			Config: map[string]any{execution.InteractiveEvidenceBindingsConfigKey: map[string]any{
				"version": 1,
				"bindings": []any{map[string]any{
					"target_field": "evidence_ref", "object_key": citation.ObjectKey,
					"parts": []any{map[string]any{"field": "reference"}},
				}},
			}},
			InteractiveOutputSchema: map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{"evidence_ref": map[string]any{"type": "string"}},
				"required":   []any{"evidence_ref"},
			},
		}},
		Steps: []agentsdk.ConversationStepView{{Calls: []agentsdk.ConversationToolView{{
			Status: "completed", Citations: []agentsdk.ConversationCitation{citation},
		}}}},
	}
	resolved, err := service.deriveInteractiveAnswerEvidence(t.Context(), persistence.ConversationClaim{}, 100, run, `{"message":"Verified [[cite:business-citation]]","structured":{"evidence_ref":"pending"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if repo.batchCalls != 1 || repo.before != 100 {
		t.Fatalf("history batch calls=%d before=%d", repo.batchCalls, repo.before)
	}
	envelope, ok := decodeInteractiveConversationEnvelope(resolved)
	if !ok || envelope.Structured["evidence_ref"] != "change_request:CHG-204" {
		t.Fatalf("resolved interactive evidence=%s", resolved)
	}
}
