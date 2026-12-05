package application

import (
	"encoding/json"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestArgumentFeedbackLocatesRealArtifactEditSchemaFailure(t *testing.T) {
	catalog, err := compileConversationTools(standardConversationToolProtocolRegistry(), agentsdk.ArtifactConversationTools())
	if err != nil {
		t.Fatal(err)
	}
	err = catalog["artifact_edit"].validateInput([]byte(`{"id":"art_test","expected_version":1,"patch":{"kind":"markdown","text":[{"find":"private original text","replace":"replacement"}]}}`), 1<<20)
	if err == nil {
		t.Fatal("invalid patch accepted")
	}
	result, err := conversationArgumentFailure(err)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Issues []struct {
			Path, Keyword string
			Properties    []string
		}
	}
	if json.Unmarshal(result.Content, &out) != nil || len(out.Issues) != 1 || out.Issues[0].Path != "/patch" || out.Issues[0].Keyword != "additionalProperties" || len(out.Issues[0].Properties) != 1 || out.Issues[0].Properties[0] != "kind" {
		t.Fatalf("missing actionable field feedback: %s", result.Content)
	}
	if strings.Contains(string(result.Content), "private original text") || strings.Contains(string(result.Content), "agent.invalid") {
		t.Fatal("feedback echoed values or internal schema location")
	}
}

func TestArgumentFeedbackBoundsManyErrorsAndRejectsInvalidJSON(t *testing.T) {
	schema, err := compileConversationSchema(json.RawMessage(`{"type":"array","items":{"type":"integer"}}`))
	if err != nil {
		t.Fatal(err)
	}
	values := make([]string, 100)
	for i := range values {
		values[i] = strings.Repeat("private", 100)
	}
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	result, err := conversationArgumentFailure(validateToolJSON(schema, raw))
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Issues []json.RawMessage }
	if json.Unmarshal(result.Content, &out) != nil || len(out.Issues) != 4 || len(result.Content) > 8192 || strings.Contains(string(result.Content), "private") {
		t.Fatal("unbounded or value-bearing feedback")
	}
	invalid, err := conversationArgumentFailure(validateToolJSON(schema, []byte(`{"password":"hidden-value"`)))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(invalid.Content) || strings.Contains(string(invalid.Content), "hidden-value") {
		t.Fatal("invalid JSON feedback echoed input")
	}
}

func TestAgentRejectsOpenBusinessFilterValuesBeforeToolDispatch(t *testing.T) {
	definitions := append(agentsdk.BusinessConversationTools(), agentsdk.BusinessRelationConversationTools()...)
	catalog, err := compileConversationTools(standardConversationToolProtocolRegistry(), definitions)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		key     string
		valid   string
		invalid string
	}{
		{
			key:     "query_records",
			valid:   `{"object_key":"account","filters":[{"field":"amount","operator":"gte","value":10.5}]}`,
			invalid: `{"object_key":"account","filters":[{"field":"amount","operator":"gte","value":{"untyped":10.5}}]}`,
		},
		{
			key:     "query_related_records",
			valid:   `{"object_key":"account","record_id":"account-1","relation_key":"forward:owner","filters":[{"field":"owner","operator":"is_null","value":null}]}`,
			invalid: `{"object_key":"account","record_id":"account-1","relation_key":"forward:owner","filters":[{"field":"owner","operator":"is_null","value":"null"}]}`,
		},
	}
	for _, test := range tests {
		tool := catalog[test.key]
		if tool.definition.Version != "2" {
			t.Fatalf("%s version=%s, want 2", test.key, tool.definition.Version)
		}
		if err := tool.validateInput([]byte(test.valid), 1<<20); err != nil {
			t.Errorf("%s rejected typed filter: %v", test.key, err)
		}
		if err := tool.validateInput([]byte(test.invalid), 1<<20); err == nil {
			t.Errorf("%s accepted open or mismatched filter value", test.key)
		}
	}
}
