package execution

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"

	sdk "github.com/domainry/domainry-agent-sdk"
)

// TaskCompletionSubmitContract owns the model-facing completion_submit
// protocol for one frozen Run. Direct assessed tasks use a narrow contract;
// evidence-producing tasks keep the complete SDK protocol.
type TaskCompletionSubmitContract struct {
	definition sdk.ConversationToolDefinition
	direct     bool
	runID      string
}

// DirectTaskCompletionRun reports whether every value omitted by the narrow
// protocol can be assigned authoritatively by the server. A task with business
// tools, sources, dependencies, handoff state, or either kind of plan retains
// the full evidence protocol.
func DirectTaskCompletionRun(run sdk.ConversationRun) bool {
	task := run.BackgroundTask
	return task != nil && task.CompletionMode == sdk.ConversationTaskCompletionModeAssessed &&
		task.DelegationID == "" && task.FollowUp == nil && task.Handoff == nil &&
		task.PlanVersion == 0 && len(task.ToolScope) == 0 && len(task.Dependencies) == 0 &&
		len(task.Requirements.Sources) == 0 && run.Plan == nil
}

// NewTaskCompletionSubmitContract compiles the exact completion_submit schema
// persisted on, authorized for, and shown to one background Run.
func NewTaskCompletionSubmitContract(run sdk.ConversationRun) (TaskCompletionSubmitContract, error) {
	if run.BackgroundTask == nil {
		return TaskCompletionSubmitContract{}, fmt.Errorf("completion_submit requires a background task")
	}
	definition, err := sdk.ConversationTaskCompletionSubmitToolForData(run.BackgroundTask.CompletionDataSchema)
	if err != nil {
		return TaskCompletionSubmitContract{}, err
	}
	contract := TaskCompletionSubmitContract{definition: definition, direct: DirectTaskCompletionRun(run), runID: run.ID}
	if contract.direct {
		definition, err = directTaskCompletionSubmitDefinition(definition, run.BackgroundTask.CompletionDataSchema)
		if err != nil {
			return TaskCompletionSubmitContract{}, err
		}
		contract.definition = definition
	}
	return contract, nil
}

func directTaskCompletionSubmitDefinition(base sdk.ConversationToolDefinition, dataSchema json.RawMessage) (sdk.ConversationToolDefinition, error) {
	properties := map[string]any{
		"summary": map[string]any{"type": "string", "minLength": 1, "maxLength": 8192},
		"conditions": map[string]any{
			"type": "array", "minItems": 1, "maxItems": 32,
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"verdict": map[string]any{"enum": []string{"met", "unmet", "unknown"}},
					"basis":   map[string]any{"type": "string", "minLength": 1, "maxLength": 4096},
				},
				"required": []string{"verdict", "basis"}, "additionalProperties": false,
			},
		},
	}
	required := []string{"summary", "conditions"}
	if len(dataSchema) > 0 {
		var data any
		if err := json.Unmarshal(dataSchema, &data); err != nil {
			return sdk.ConversationToolDefinition{}, fmt.Errorf("completion_submit data schema is invalid: %w", err)
		}
		properties["data"] = data
		required = append(required, "data")
	}
	input, err := json.Marshal(map[string]any{
		"type": "object", "properties": properties, "required": required, "additionalProperties": false,
	})
	if err != nil {
		return sdk.ConversationToolDefinition{}, fmt.Errorf("encode direct completion_submit schema: %w", err)
	}
	base.Description = "Submit the current direct task result. Provide a concise summary, the required structured data when present, and one verdict/basis item for each completion condition in agreement order. The server binds task identity, revisions, condition indexes, empty receipt sets, and empty artifact sets."
	base.InputSchema = input
	return base, nil
}

// Definition returns an owned copy so a caller cannot mutate the contract
// used by authorization or durable execution.
func (contract TaskCompletionSubmitContract) Definition() sdk.ConversationToolDefinition {
	definition := contract.definition
	definition.InputSchema = append(json.RawMessage(nil), contract.definition.InputSchema...)
	definition.OutputSchema = append(json.RawMessage(nil), contract.definition.OutputSchema...)
	return definition
}

func (contract TaskCompletionSubmitContract) Direct() bool { return contract.direct }

type directTaskCompletionSubmit struct {
	Summary    string          `json:"summary"`
	Data       json.RawMessage `json:"data,omitempty"`
	Conditions []struct {
		Verdict string `json:"verdict"`
		Basis   string `json:"basis"`
	} `json:"conditions"`
}

// Bind converts model-owned arguments into the canonical SDK submission.
// Direct-task identity and revisions are never trusted from model JSON.
func (contract TaskCompletionSubmitContract) Bind(arguments []byte, callID string, expectedRevision, agreementRevision int64) (sdk.ConversationTaskCompletionSubmit, error) {
	if !contract.direct {
		var submit sdk.ConversationTaskCompletionSubmit
		if err := json.Unmarshal(arguments, &submit); err != nil {
			return sdk.ConversationTaskCompletionSubmit{}, fmt.Errorf("decode completion_submit: %w", err)
		}
		return submit, nil
	}
	if callID == "" || contract.runID == "" {
		return sdk.ConversationTaskCompletionSubmit{}, fmt.Errorf("direct completion_submit identity is incomplete")
	}
	var input directTaskCompletionSubmit
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return sdk.ConversationTaskCompletionSubmit{}, fmt.Errorf("decode direct completion_submit: %w", err)
	}
	if err := rejectTrailingCompletionJSON(decoder); err != nil {
		return sdk.ConversationTaskCompletionSubmit{}, err
	}
	conditions := make([]sdk.ConversationConditionAssessment, len(input.Conditions))
	for index := range input.Conditions {
		conditions[index] = sdk.ConversationConditionAssessment{
			Condition: index, Verdict: input.Conditions[index].Verdict, Basis: input.Conditions[index].Basis,
			Receipts: []sdk.ConversationResultReference{},
		}
	}
	digest := sha256.Sum256([]byte(contract.runID + "\x00" + callID))
	return sdk.ConversationTaskCompletionSubmit{
		ClientID: "completion-" + hex.EncodeToString(digest[:16]), ExpectedRevision: expectedRevision,
		AgreementRevision: agreementRevision, Summary: input.Summary, Data: append(json.RawMessage(nil), input.Data...),
		Conditions: conditions, Artifacts: []sdk.ConversationArtifactReference{},
	}, nil
}

func rejectTrailingCompletionJSON(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("direct completion_submit contains trailing JSON")
		}
		return fmt.Errorf("decode direct completion_submit trailing JSON: %w", err)
	}
	return nil
}
