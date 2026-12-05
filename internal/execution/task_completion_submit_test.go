package execution

import (
	"encoding/json"
	"reflect"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
)

func TestDirectTaskCompletionContractBindsServerOwnedFields(t *testing.T) {
	t.Parallel()

	run := sdk.ConversationRun{ID: "run-direct", BackgroundTask: &sdk.ConversationTaskExecution{
		TaskID: "task", CompletionMode: sdk.ConversationTaskCompletionModeAssessed, AgreementRevision: 3,
		CompletionDataSchema: json.RawMessage(`{"type":"object","properties":{"verified":{"const":true}},"required":["verified"],"additionalProperties":false}`),
	}}
	contract, err := NewTaskCompletionSubmitContract(run)
	if err != nil || !contract.Direct() {
		t.Fatalf("contract=%+v err=%v", contract, err)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err = json.Unmarshal(contract.Definition().InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Properties) != 3 || schema.Properties["summary"] == nil || schema.Properties["data"] == nil || schema.Properties["conditions"] == nil ||
		!reflect.DeepEqual(schema.Required, []string{"summary", "conditions", "data"}) {
		t.Fatalf("direct schema=%s", contract.Definition().InputSchema)
	}
	for _, serverOwned := range []string{"client_id", "expected_revision", "agreement_revision", "artifacts"} {
		if schema.Properties[serverOwned] != nil {
			t.Fatalf("server-owned field %q remained model-facing: %s", serverOwned, contract.Definition().InputSchema)
		}
	}
	arguments := []byte(`{"summary":"verified","data":{"verified":true},"conditions":[{"verdict":"met","basis":"data passed"},{"verdict":"unknown","basis":"needs review"}]}`)
	submit, err := contract.Bind(arguments, "provider-call", 7, 3)
	if err != nil {
		t.Fatal(err)
	}
	if submit.ClientID == "" || submit.ExpectedRevision != 7 || submit.AgreementRevision != 3 || submit.Summary != "verified" || len(submit.Conditions) != 2 || submit.Conditions[0].Condition != 0 || submit.Conditions[1].Condition != 1 || len(submit.Conditions[0].Receipts) != 0 || len(submit.Artifacts) != 0 {
		t.Fatalf("bound submit=%+v", submit)
	}
	replayed, err := contract.Bind(arguments, "provider-call", 7, 3)
	if err != nil || replayed.ClientID != submit.ClientID {
		t.Fatalf("unstable direct identity: first=%q replay=%q err=%v", submit.ClientID, replayed.ClientID, err)
	}
	if _, err = contract.Bind([]byte(`{"summary":"verified","conditions":[{"verdict":"met","basis":"ok"}],"expected_revision":99}`), "provider-call", 7, 3); err == nil {
		t.Fatal("direct contract accepted a model-owned revision")
	}
}

func TestEvidenceTaskCompletionContractKeepsFullProtocol(t *testing.T) {
	t.Parallel()

	run := sdk.ConversationRun{ID: "run-evidence", BackgroundTask: &sdk.ConversationTaskExecution{
		TaskID: "task", CompletionMode: sdk.ConversationTaskCompletionModeAssessed,
		ToolScope: []sdk.ConversationTaskToolScope{{Key: "read_status"}},
	}}
	contract, err := NewTaskCompletionSubmitContract(run)
	if err != nil || contract.Direct() {
		t.Fatalf("contract=%+v err=%v", contract, err)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(contract.Definition().InputSchema, &schema) != nil || schema.Properties["client_id"] == nil || schema.Properties["expected_revision"] == nil || schema.Properties["agreement_revision"] == nil || schema.Properties["artifacts"] == nil {
		t.Fatalf("full evidence schema was narrowed: %s", contract.Definition().InputSchema)
	}
	arguments := []byte(`{"client_id":"client","expected_revision":2,"agreement_revision":4,"summary":"verified","conditions":[],"artifacts":[]}`)
	submit, err := contract.Bind(arguments, "provider-call", 99, 99)
	if err != nil || submit.ClientID != "client" || submit.ExpectedRevision != 2 || submit.AgreementRevision != 4 {
		t.Fatalf("full submit=%+v err=%v", submit, err)
	}
}
