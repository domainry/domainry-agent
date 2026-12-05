package agent

import (
	"encoding/json"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

// conversationToolRecordColumns is the authoritative physical projection of a
// Tool execution. payload_json contains only the cold value fields needed for
// exact replay; identity, state, recovery, lease/fence and timestamps have one
// authoritative representation in the physical columns below.
var conversationToolRecordColumns = []string{
	"owner_key", "conversation_id", "run_id", "step_no", "call_key",
	"call_id", "parent_call_id", "dispatch_index", "tool_key", "tool_version",
	"action_key", "effect_kind", "idempotency_key", "state",
	"authorization_status", "authorization_revision", "result_status", "error_code",
	"lease_owner", "fencing_token", "created_at", "updated_at", "payload_json",
}

type conversationToolRecordScanner interface {
	Scan(...any) error
}

type conversationToolRecord struct {
	ownerKey, conversationID, runID, callKey                          string
	step, dispatchIndex                                               int
	callID, parentCallID, toolKey, toolVersion, actionKey, effect     string
	idempotencyKey, state, authorizationStatus, authorizationRevision string
	resultStatus, errorCode, leaseOwner                               string
	fence, createdAt, updatedAt                                       int64
	payload                                                           []byte
}

const conversationToolPayloadVersion = 1

type conversationToolPayload struct {
	Version       int                                     `json:"version"`
	ReusedFrom    *agentsdk.ConversationResultReference   `json:"reused_from,omitempty"`
	Inspection    *persistence.ConversationToolInspection `json:"inspection,omitempty"`
	Arguments     string                                  `json:"arguments"`
	Definition    conversationToolDefinitionPayload       `json:"definition"`
	Authorization conversationToolAuthorizationPayload    `json:"authorization"`
	Result        *conversationToolResultPayload          `json:"result,omitempty"`
}

type conversationToolDefinitionPayload struct {
	Description    string                 `json:"description"`
	InputSchema    json.RawMessage        `json:"input_schema"`
	OutputSchema   json.RawMessage        `json:"output_schema"`
	Idempotency    string                 `json:"idempotency"`
	Parallelism    string                 `json:"parallelism,omitempty"`
	ExecutionPlan  []toolsdk.ProgressStep `json:"execution_plan,omitempty"`
	TimeoutMillis  int                    `json:"timeout_ms"`
	MaxOutputBytes int                    `json:"max_output_bytes"`
}

type conversationToolAuthorizationPayload struct {
	UserTimezone string         `json:"user_timezone,omitempty"`
	Evidence     map[string]any `json:"evidence,omitempty"`
}

type conversationToolResultPayload struct {
	Completion string             `json:"completion,omitempty"`
	Content    json.RawMessage    `json:"content,omitempty"`
	ResourceID string             `json:"resource_id,omitempty"`
	Citations  []toolsdk.Citation `json:"citations,omitempty"`
}

func encodeConversationToolPayload(record persistence.ConversationToolExecution) ([]byte, error) {
	if record.Call.Name == "" || record.Definition.Key != record.Call.Name {
		return nil, conversationError("conflict", "tool_definition_changed")
	}
	payload := conversationToolPayload{
		Version: conversationToolPayloadVersion, ReusedFrom: record.ReusedFrom, Inspection: record.Inspection,
		Arguments: record.Call.Arguments,
		Definition: conversationToolDefinitionPayload{
			Description: record.Definition.Description, InputSchema: record.Definition.InputSchema, OutputSchema: record.Definition.OutputSchema,
			Idempotency: record.Definition.Idempotency, Parallelism: record.Definition.Parallelism, ExecutionPlan: record.Definition.ExecutionPlan,
			TimeoutMillis: record.Definition.TimeoutMillis, MaxOutputBytes: record.Definition.MaxOutputBytes,
		},
		Authorization: conversationToolAuthorizationPayload{UserTimezone: record.Authorization.UserTimezone, Evidence: record.Authorization.Evidence},
	}
	if record.Result != nil {
		payload.Result = &conversationToolResultPayload{
			Completion: record.Result.Completion, Content: record.Result.Content, ResourceID: record.Result.ResourceID, Citations: record.Result.Citations,
		}
	}
	raw, err := marshalDurableJSON(payload)
	if err != nil {
		return nil, fmt.Errorf("encode Conversation Tool cold payload %q: %w", record.Call.ID, err)
	}
	return raw, nil
}

func conversationToolAuthorizationFromPhysical(status, revision string, payload conversationToolAuthorizationPayload) (agentsdk.ConversationToolAuthorization, error) {
	out := agentsdk.ConversationToolAuthorization{UserTimezone: payload.UserTimezone, Revision: revision, Evidence: payload.Evidence}
	switch status {
	case "":
		if revision != "" {
			return out, conversationError("conflict", "tool_authorization_state_invalid")
		}
	case "granted":
		out.Granted = true
	case "confirmation_required":
		out.ConfirmationRequired = true
	case "denied":
		if revision == "" {
			return out, conversationError("conflict", "tool_authorization_state_invalid")
		}
	default:
		return out, conversationError("conflict", "tool_authorization_state_invalid")
	}
	return out, nil
}

func conversationToolResultFromPhysical(status, errorCode string, payload *conversationToolResultPayload) (*agentsdk.ConversationToolResult, error) {
	if status == "" {
		if payload != nil || errorCode != "" {
			return nil, conversationError("conflict", "tool_result_state_invalid")
		}
		return nil, nil
	}
	if payload == nil {
		return nil, conversationError("conflict", "tool_result_state_invalid")
	}
	return &agentsdk.ConversationToolResult{
		Completion: payload.Completion, Status: status, Content: payload.Content, ErrorCode: errorCode,
		ResourceID: payload.ResourceID, Citations: payload.Citations,
	}, nil
}

func conversationToolStateValid(state, resultStatus string) bool {
	switch state {
	case "queued":
		return resultStatus == ""
	case "started":
		return resultStatus == ""
	case "uncertain":
		return resultStatus == "uncertain"
	case "completed":
		return resultStatus != "" && resultStatus != "uncertain"
	default:
		return false
	}
}

func conversationToolAuthorizationStatus(value agentsdk.ConversationToolAuthorization) string {
	switch {
	case value.ConfirmationRequired:
		return "confirmation_required"
	case value.Granted:
		return "granted"
	case value.Revision != "":
		return "denied"
	default:
		return ""
	}
}

func conversationToolResultState(value *agentsdk.ConversationToolResult) (string, string) {
	if value == nil {
		return "", ""
	}
	return value.Status, value.ErrorCode
}

func conversationToolRecordValues(ownerKey, conversationID, runID string, step int, record persistence.ConversationToolExecution, raw []byte) []any {
	resultStatus, errorCode := conversationToolResultState(record.Result)
	return []any{
		ownerKey, conversationID, runID, step, conversationStringHash(record.Call.ID),
		record.Call.ID, record.ParentCallID, record.DispatchIndex, record.Call.Name, record.Definition.Version,
		record.Definition.ActionKey, record.Definition.Effect, record.IdempotencyKey, record.State,
		conversationToolAuthorizationStatus(record.Authorization), record.Authorization.Revision, resultStatus, errorCode,
		record.LeaseOwner, record.Fence, record.CreatedAt.UnixMilli(), record.UpdatedAt.UnixMilli(), raw,
	}
}

func conversationToolImmutablePredicate(record persistence.ConversationToolExecution) query.Predicate {
	return query.And(
		query.Equal("call_key", conversationStringHash(record.Call.ID)),
		query.Equal("call_id", record.Call.ID),
		query.Equal("parent_call_id", record.ParentCallID),
		query.Equal("dispatch_index", record.DispatchIndex),
		query.Equal("tool_key", record.Call.Name),
		query.Equal("tool_version", record.Definition.Version),
		query.Equal("action_key", record.Definition.ActionKey),
		query.Equal("effect_kind", record.Definition.Effect),
		query.Equal("idempotency_key", record.IdempotencyKey),
		query.Equal("created_at", record.CreatedAt.UnixMilli()),
	)
}

func conversationToolUpdateCase(column string, records []persistence.ConversationToolExecution, value func(persistence.ConversationToolExecution) any) query.Expression {
	first := query.Equal("call_key", conversationStringHash(records[0].Call.ID))
	expression := query.CaseWhen(first, value(records[0]))
	for _, record := range records[1:] {
		expression.When(query.Equal("call_key", conversationStringHash(record.Call.ID)), value(record))
	}
	return expression.Else(query.Column(column))
}

func scanConversationToolRecord(scanner conversationToolRecordScanner) (persistence.ConversationToolExecution, error) {
	_, record, err := scanConversationToolRecordWithPhysical(scanner)
	return record, err
}

func scanConversationToolRecordWithPhysical(scanner conversationToolRecordScanner) (conversationToolRecord, persistence.ConversationToolExecution, error) {
	var physical conversationToolRecord
	err := scanner.Scan(
		&physical.ownerKey, &physical.conversationID, &physical.runID, &physical.step, &physical.callKey,
		&physical.callID, &physical.parentCallID, &physical.dispatchIndex, &physical.toolKey, &physical.toolVersion,
		&physical.actionKey, &physical.effect, &physical.idempotencyKey, &physical.state,
		&physical.authorizationStatus, &physical.authorizationRevision, &physical.resultStatus, &physical.errorCode,
		&physical.leaseOwner, &physical.fence, &physical.createdAt, &physical.updatedAt, &physical.payload,
	)
	if err != nil {
		return physical, persistence.ConversationToolExecution{}, err
	}
	var payload conversationToolPayload
	if err = unmarshalDurableJSON(physical.payload, &payload); err != nil {
		return physical, persistence.ConversationToolExecution{}, fmt.Errorf("decode Conversation Tool cold payload %q: %w", physical.callID, err)
	}
	if payload.Version != conversationToolPayloadVersion || physical.callID == "" || physical.toolKey == "" ||
		physical.callKey != conversationStringHash(physical.callID) || !conversationToolStateValid(physical.state, physical.resultStatus) {
		return physical, persistence.ConversationToolExecution{}, conversationError("conflict", "tool_projection_invalid")
	}
	authorization, err := conversationToolAuthorizationFromPhysical(physical.authorizationStatus, physical.authorizationRevision, payload.Authorization)
	if err != nil {
		return physical, persistence.ConversationToolExecution{}, err
	}
	result, err := conversationToolResultFromPhysical(physical.resultStatus, physical.errorCode, payload.Result)
	if err != nil {
		return physical, persistence.ConversationToolExecution{}, err
	}
	record := persistence.ConversationToolExecution{
		ParentCallID: physical.parentCallID, DispatchIndex: physical.dispatchIndex, ReusedFrom: payload.ReusedFrom, Inspection: payload.Inspection,
		Step: physical.step, Call: agentsdk.ConversationToolCall{ID: physical.callID, Name: physical.toolKey, Arguments: payload.Arguments},
		Definition: agentsdk.ConversationToolDefinition{
			Key: physical.toolKey, Version: physical.toolVersion, Description: payload.Definition.Description,
			InputSchema: payload.Definition.InputSchema, OutputSchema: payload.Definition.OutputSchema,
			ActionKey: physical.actionKey, Effect: physical.effect, Idempotency: payload.Definition.Idempotency,
			Parallelism: payload.Definition.Parallelism, ExecutionPlan: payload.Definition.ExecutionPlan,
			TimeoutMillis: payload.Definition.TimeoutMillis, MaxOutputBytes: payload.Definition.MaxOutputBytes,
		},
		IdempotencyKey: physical.idempotencyKey, Authorization: authorization, State: physical.state, Result: result,
		CreatedAt: time.UnixMilli(physical.createdAt).UTC(), UpdatedAt: time.UnixMilli(physical.updatedAt).UTC(),
		LeaseOwner: physical.leaseOwner, Fence: physical.fence,
	}
	return physical, record, nil
}
