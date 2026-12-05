package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-orm/query"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

const conversationToolBatchEventItemLimit = 128

type conversationToolBatchEvent struct {
	Step    int                              `json:"step"`
	Attempt int                              `json:"attempt"`
	Items   []conversationToolBatchEventItem `json:"items"`
}

type conversationToolBatchEventItem struct {
	CallID                string                                `json:"call_id"`
	Tool                  string                                `json:"tool"`
	ActionKey             string                                `json:"action_key,omitempty"`
	AuthorizationStatus   string                                `json:"authorization_status,omitempty"`
	AuthorizationRevision string                                `json:"authorization_revision,omitempty"`
	Status                string                                `json:"status,omitempty"`
	Effect                string                                `json:"effect,omitempty"`
	Completion            string                                `json:"completion,omitempty"`
	ErrorCode             string                                `json:"error_code,omitempty"`
	ResourceID            string                                `json:"resource_id,omitempty"`
	ResultPreview         string                                `json:"result_preview,omitempty"`
	ResultTruncated       bool                                  `json:"result_truncated,omitempty"`
	ResultReference       *agentsdk.ConversationResultReference `json:"result_reference,omitempty"`
	Citations             []agentsdk.ConversationCitation       `json:"citations,omitempty"`
	Stages                []toolsdk.ProgressStep                `json:"stages,omitempty"`
	UpdatedAt             time.Time                             `json:"updated_at,omitempty"`
}

func decodeConversationToolBatchEvent(data any) (conversationToolBatchEvent, error) {
	var event conversationToolBatchEvent
	raw, err := marshalDurableJSON(data)
	if err != nil {
		return event, fmt.Errorf("encode conversation Tool batch event: %w", err)
	}
	if err = unmarshalDurableJSON(raw, &event); err != nil {
		return event, fmt.Errorf("decode conversation Tool batch event: %w", err)
	}
	if event.Step < 0 || event.Step >= 256 || len(event.Items) == 0 || len(event.Items) > conversationToolBatchEventItemLimit {
		return event, conversationError("bad_request", "tool_batch_event_invalid")
	}
	seen := make(map[string]struct{}, len(event.Items))
	for _, item := range event.Items {
		if !executionText(item.CallID, 256, true) {
			return event, conversationError("bad_request", "tool_batch_event_invalid")
		}
		if _, duplicate := seen[item.CallID]; duplicate {
			return event, conversationError("bad_request", "tool_batch_event_invalid")
		}
		seen[item.CallID] = struct{}{}
		if len(item.Stages) > 32 {
			return event, conversationError("bad_request", "tool_batch_event_invalid")
		}
		if len(item.Stages) > 0 && item.UpdatedAt.IsZero() {
			return event, conversationError("bad_request", "tool_batch_event_invalid")
		}
	}
	return event, nil
}

func projectionClaim(scope enterpriseconversation.ToolProjectionScope) agentpersistence.ConversationClaim {
	return agentpersistence.ConversationClaim{
		Authority: scope.Authority,
		Run:       conversationRunIdentity(scope.RunID, scope.ConversationID),
		Owner:     scope.LeaseOwner,
		Fence:     scope.Fence,
	}
}

func (s *ConversationStore) startConversationToolBatch(ctx context.Context, tx *sql.Tx, projection enterpriseconversation.ToolStartProjection) error {
	claim := projectionClaim(projection.Scope)
	row, err := s.claimed(ctx, tx, claim)
	if err != nil {
		return err
	}
	var step agentpersistence.ConversationExecutionStep
	found, err := s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, projection.Scope.Step), &step)
	if err != nil {
		return err
	}
	if !found || step.Result == nil || step.Result.FinishReason != "tool_calls" {
		return conversationError("conflict", "step_not_ready")
	}
	callIndexes := make(map[string]int, len(step.Result.Message.ToolCalls))
	definitions := make(map[string]agentsdk.ConversationToolDefinition, len(step.Input.Tools))
	for index, call := range step.Result.Message.ToolCalls {
		callIndexes[call.ID] = index
	}
	for _, definition := range step.Input.Tools {
		definitions[definition.Key] = definition
	}
	nested := projection.Items[0].ParentCallID != ""
	for _, item := range projection.Items[1:] {
		if (item.ParentCallID != "") != nested {
			return conversationError("conflict", "tool_batch_invalid")
		}
	}
	if nested && len(projection.Items) != 1 {
		// run_code dispatches are discovered sequentially by the deterministic
		// sandbox. A known model-step collection still uses the true batch path;
		// a dynamic child is one newly discovered Effect attempt.
		return conversationError("conflict", "tool_batch_invalid")
	}
	selected := make([]int, len(projection.Items))
	for index, item := range projection.Items {
		definition, definitionExists := definitions[item.Call.Name]
		if !definitionExists {
			return errors.Join(conversationError("conflict", "tool_changed"), fmt.Errorf("frozen Conversation Tool definition %q is missing", item.Call.Name))
		}
		if !nested {
			callIndex, exists := callIndexes[item.Call.ID]
			if !exists {
				return errors.Join(conversationError("conflict", "tool_changed"), fmt.Errorf("frozen Conversation Tool call %q is missing", item.Call.ID))
			}
			callEqual, compareErr := conversationValuesEqual(step.Result.Message.ToolCalls[callIndex], item.Call)
			if compareErr != nil {
				return fmt.Errorf("compare started Conversation Tool call: %w", compareErr)
			}
			if !callEqual {
				return errors.Join(conversationError("conflict", "tool_changed"), fmt.Errorf("frozen Conversation Tool call %q changed", item.Call.ID))
			}
			selected[index] = callIndex
		}
		if !sameConversationToolDefinition(definition, item.Definition) {
			return errors.Join(conversationError("conflict", "tool_changed"), fmt.Errorf("frozen Conversation Tool definition %q changed", item.Call.Name))
		}
	}
	readCallIDs := make([]string, 0, len(projection.Items)+1)
	if nested {
		readCallIDs = append(readCallIDs, projection.Items[0].ParentCallID)
	} else {
		for index := 1; index < len(selected); index++ {
			if selected[index] <= selected[index-1] {
				return conversationError("conflict", "tool_batch_invalid")
			}
		}
		requiredBefore := selected[0]
		for index := 0; index < requiredBefore; index++ {
			readCallIDs = append(readCallIDs, step.Result.Message.ToolCalls[index].ID)
		}
	}
	for _, item := range projection.Items {
		readCallIDs = append(readCallIDs, item.Call.ID)
	}
	existing, err := s.readConversationToolBatch(ctx, tx, claim, projection.Scope.Step, readCallIDs)
	if err != nil {
		return err
	}
	if nested {
		item := projection.Items[0]
		parent, parentExists := existing[item.ParentCallID]
		child, childExists := existing[item.Call.ID]
		if !parentExists || parent.ParentCallID != "" || parent.Call.Name != agentsdk.ConversationCodeToolKey || parent.State != "started" && parent.State != "uncertain" {
			return conversationError("conflict", "code_parent_not_running")
		}
		if !childExists || child.ParentCallID != item.ParentCallID || child.DispatchIndex != item.DispatchIndex || child.State != "queued" && child.State != "started" && child.State != "completed" {
			return conversationError("conflict", "code_dispatch_changed")
		}
	} else {
		requiredBefore := selected[0]
		for index := 0; index < requiredBefore; index++ {
			previous, exists := existing[step.Result.Message.ToolCalls[index].ID]
			if !exists || previous.State != "completed" {
				return conversationError("conflict", "previous_tool_incomplete")
			}
		}
	}
	now := time.Now().UTC()
	inserts := make([]agentpersistence.ConversationToolExecution, 0, len(projection.Items))
	updates := make([]agentpersistence.ConversationToolExecution, 0, len(projection.Items))
	eventItems := make([]conversationToolBatchEventItem, 0, len(projection.Items))
	for _, item := range projection.Items {
		record, exists := existing[item.Call.ID]
		if exists {
			callEqual, compareErr := conversationValuesEqual(record.Call, item.Call)
			if compareErr != nil {
				return fmt.Errorf("compare replayed Conversation Tool call: %w", compareErr)
			}
			if !callEqual || !sameConversationToolDefinition(record.Definition, item.Definition) || record.IdempotencyKey != item.IdempotencyKey || record.ParentCallID != item.ParentCallID || record.DispatchIndex != item.DispatchIndex {
				return conversationError("conflict", "tool_call_changed")
			}
			if record.State == "completed" && (record.Result == nil || record.Result.Status != "failed") {
				continue
			}
			// A retryable failed Effect remains immutable in the Harness attempt
			// ledger, while this product row is the current call projection. A new
			// Kernel-approved start may therefore replace only the failed current
			// receipt; successful and uncertain receipts remain terminal here.
			record.Result = nil
			record.Authorization, record.LeaseOwner, record.Fence, record.UpdatedAt = item.Authorization, claim.Owner, claim.Fence, now
			record.State = "started"
			updates = append(updates, record)
		} else {
			record = agentpersistence.ConversationToolExecution{
				ParentCallID: item.ParentCallID, DispatchIndex: item.DispatchIndex,
				Step: projection.Scope.Step, Call: item.Call, Definition: item.Definition, IdempotencyKey: item.IdempotencyKey,
				Authorization: item.Authorization, State: "started", CreatedAt: now, UpdatedAt: now, LeaseOwner: claim.Owner, Fence: claim.Fence,
			}
			inserts = append(inserts, record)
		}
		authorizationStatus := "denied"
		if item.Authorization.Granted {
			authorizationStatus = "granted"
		}
		eventItems = append(eventItems, conversationToolBatchEventItem{
			CallID: item.Call.ID, Tool: item.Call.Name, ActionKey: item.Definition.ActionKey, Effect: item.Definition.Effect,
			AuthorizationStatus: authorizationStatus, AuthorizationRevision: item.Authorization.Revision,
			Stages: append([]toolsdk.ProgressStep(nil), item.Definition.ExecutionPlan...), UpdatedAt: now,
		})
	}
	if err = s.insertConversationToolBatch(ctx, tx, claim, projection.Scope.Step, inserts); err != nil {
		return err
	}
	if err = s.updateConversationToolBatch(ctx, tx, claim, projection.Scope.Step, updates); err != nil {
		return err
	}
	if len(eventItems) == 0 {
		return nil
	}
	old := row
	if err = s.event(ctx, tx, &row, "tools.started", map[string]any{"step": projection.Scope.Step, "attempt": row.Run.Attempt, "items": eventItems}); err != nil {
		return err
	}
	return s.saveRun(ctx, tx, row, old)
}

func sameConversationToolDefinition(left, right agentsdk.ConversationToolDefinition) bool {
	leftDigest := conversationToolDefinitionHash(left)
	return leftDigest != "" && leftDigest == conversationToolDefinitionHash(right)
}

func conversationToolDefinitionHash(definition agentsdk.ConversationToolDefinition) string {
	digest, err := enterpriseconversation.ToolDefinitionDigest(definition)
	if err != nil {
		return ""
	}
	return string(digest)
}

func (s *ConversationStore) settleConversationToolBatch(ctx context.Context, tx *sql.Tx, projection enterpriseconversation.ToolSettleProjection) error {
	claim := projectionClaim(projection.Scope)
	row, err := s.claimed(ctx, tx, claim)
	if err != nil {
		return err
	}
	callIDs := make([]string, len(projection.Items))
	for index, item := range projection.Items {
		callIDs[index] = item.CallID
	}
	existing, err := s.readConversationToolBatch(ctx, tx, claim, projection.Scope.Step, callIDs)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	updates := make([]agentpersistence.ConversationToolExecution, 0, len(projection.Items))
	eventItems := make([]conversationToolBatchEventItem, 0, len(projection.Items))
	reconciliationResolved := false
	for _, item := range projection.Items {
		record, exists := existing[item.CallID]
		if !exists {
			return conversationError("not_found", "tool_call_not_found")
		}
		if record.IdempotencyKey != item.IdempotencyKey {
			return conversationError("conflict", "tool_call_changed")
		}
		if record.State == "completed" {
			resultEqual, compareErr := conversationValuesEqual(record.Result, item.Result)
			if compareErr != nil {
				return fmt.Errorf("compare settled Conversation Tool result: %w", compareErr)
			}
			if !resultEqual {
				return conversationToolResultConflict("settle Conversation Tool Effect", projection.Scope.Step, item.CallID, record.State, record.Result, item.Result)
			}
			if interaction := row.Run.Interaction; interaction != nil && interaction.Kind == "reconciliation" && interaction.Step == projection.Scope.Step && interaction.CallID == item.CallID {
				reconciliationResolved = true
			}
			continue
		}
		if record.Definition.MaxOutputBytes < 1 || len(item.Result.Content) > record.Definition.MaxOutputBytes {
			return conversationError("conflict", "tool_receipt_fence_changed")
		}
		toolCitations, validCitations := conversationToolResultCitations(item.Result)
		if !validCitations || item.Result.Completion != "" && (record.Definition.Effect != "write" || item.Result.Completion != "accepted" || item.Result.Status != "completed") {
			return conversationError("bad_request", "tool_result_invalid")
		}
		result := item.Result
		if result.Status == "completed" && len(record.Definition.ExecutionPlan) > 0 {
			step := conversationRunStep(&row.Run, projection.Scope.Step)
			if step == nil {
				return conversationError("conflict", "step_call_missing")
			}
			call := conversationExecutionTool(step.Calls, item.CallID)
			if call == nil || !conversationToolProgressFinished(record.Definition.ExecutionPlan, call.Progress) {
				return conversationError("conflict", "tool_progress_incomplete")
			}
		}
		record.Result, record.State, record.UpdatedAt = &result, "completed", now
		record.LeaseOwner, record.Fence = claim.Owner, claim.Fence
		if result.Status == "uncertain" {
			record.State = "uncertain"
		}
		if record.State == "completed" {
			if interaction := row.Run.Interaction; interaction != nil && interaction.Kind == "reconciliation" && interaction.Step == projection.Scope.Step && interaction.CallID == item.CallID {
				reconciliationResolved = true
			}
		}
		updates = append(updates, record)
		previewContent, projectedResourceID, projectionErr := conversationToolEventResult(result)
		if projectionErr != nil {
			return projectionErr
		}
		preview := historyPrefix(string(previewContent), 2048)
		var reference *agentsdk.ConversationResultReference
		if record.State == "completed" {
			resultHash, hashErr := conversationValueHash(result)
			if hashErr != nil {
				return fmt.Errorf("hash settled Conversation Tool result: %w", hashErr)
			}
			reference = &agentsdk.ConversationResultReference{ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: projection.Scope.Step, CallID: item.CallID, SHA256: resultHash}
		}
		eventItems = append(eventItems, conversationToolBatchEventItem{
			CallID: item.CallID, Tool: record.Call.Name, Status: result.Status, Effect: record.Definition.Effect, Completion: result.Completion,
			ErrorCode: result.ErrorCode, ResourceID: projectedResourceID, ResultPreview: preview, ResultTruncated: len(preview) < len(previewContent), ResultReference: reference, Citations: toolCitations,
		})
	}
	if err = s.updateConversationToolBatch(ctx, tx, claim, projection.Scope.Step, updates); err != nil {
		return err
	}
	old := row
	if reconciliationResolved {
		if err = s.closeRunInteraction(ctx, tx, &row, "resolved"); err != nil {
			return err
		}
	}
	if len(eventItems) > 0 {
		if err = s.event(ctx, tx, &row, "tools.settled", map[string]any{"step": projection.Scope.Step, "attempt": row.Run.Attempt, "items": eventItems}); err != nil {
			return err
		}
	}
	if !reconciliationResolved && len(eventItems) == 0 {
		return nil
	}
	return s.saveRun(ctx, tx, row, old)
}

func (s *ConversationStore) readConversationToolBatch(ctx context.Context, db conversationDB, claim agentpersistence.ConversationClaim, step int, callIDs []string) (out map[string]agentpersistence.ConversationToolExecution, err error) {
	out = make(map[string]agentpersistence.ConversationToolExecution, len(callIDs))
	if len(callIDs) == 0 {
		return out, nil
	}
	keys := make([]any, len(callIDs))
	for index, callID := range callIDs {
		keys[index] = conversationStringHash(callID)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).Columns(conversationToolRecordColumns...).
		Where(query.And(executionScope(claim, step), query.In("call_key", keys...))).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		record, scanErr := scanConversationToolRecord(rows)
		if scanErr != nil {
			err = scanErr
			return nil, err
		}
		if _, duplicate := out[record.Call.ID]; duplicate {
			return nil, conversationError("conflict", "tool_call_duplicate")
		}
		out[record.Call.ID] = record
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conversation Tool batch rows: %w", err)
	}
	return out, nil
}

func (s *ConversationStore) insertConversationToolBatch(ctx context.Context, db conversationDB, claim agentpersistence.ConversationClaim, step int, records []agentpersistence.ConversationToolExecution) error {
	if len(records) == 0 {
		return nil
	}
	builder := query.NewInsertBuilder(s.store.Renderer(), conversationToolCallTable).Columns(conversationToolRecordColumns...)
	for _, record := range records {
		raw, err := encodeConversationToolPayload(record)
		if err != nil {
			return err
		}
		if len(raw) > 4*1024*1024 {
			return conversationError("bad_request", "execution_payload_invalid")
		}
		builder.Values(conversationToolRecordValues(conversationOwner(claim.Authority), claim.Run.ConversationID, claim.Run.ID, step, record, raw)...)
	}
	statement, args, err := builder.Build()
	return conversationExec(ctx, db, statement, args, err)
}

func (s *ConversationStore) updateConversationToolBatch(ctx context.Context, db conversationDB, claim agentpersistence.ConversationClaim, step int, records []agentpersistence.ConversationToolExecution) error {
	if len(records) == 0 {
		return nil
	}
	matches := make([]query.Predicate, 0, len(records))
	payloads := make(map[string][]byte, len(records))
	for _, record := range records {
		raw, err := encodeConversationToolPayload(record)
		if err != nil {
			return err
		}
		if len(raw) > 4*1024*1024 {
			return conversationError("bad_request", "execution_payload_invalid")
		}
		matches = append(matches, conversationToolImmutablePredicate(record))
		payloads[record.Call.ID] = raw
	}
	resultStatus := func(record agentpersistence.ConversationToolExecution) any {
		status, _ := conversationToolResultState(record.Result)
		return status
	}
	errorCode := func(record agentpersistence.ConversationToolExecution) any {
		_, code := conversationToolResultState(record.Result)
		return code
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationToolCallTable).
		SetExpression("state", conversationToolUpdateCase("state", records, func(record agentpersistence.ConversationToolExecution) any { return record.State })).
		SetExpression("authorization_status", conversationToolUpdateCase("authorization_status", records, func(record agentpersistence.ConversationToolExecution) any {
			return conversationToolAuthorizationStatus(record.Authorization)
		})).
		SetExpression("authorization_revision", conversationToolUpdateCase("authorization_revision", records, func(record agentpersistence.ConversationToolExecution) any { return record.Authorization.Revision })).
		SetExpression("result_status", conversationToolUpdateCase("result_status", records, resultStatus)).
		SetExpression("error_code", conversationToolUpdateCase("error_code", records, errorCode)).
		SetExpression("lease_owner", conversationToolUpdateCase("lease_owner", records, func(record agentpersistence.ConversationToolExecution) any { return record.LeaseOwner })).
		SetExpression("fencing_token", conversationToolUpdateCase("fencing_token", records, func(record agentpersistence.ConversationToolExecution) any { return record.Fence })).
		SetExpression("updated_at", conversationToolUpdateCase("updated_at", records, func(record agentpersistence.ConversationToolExecution) any { return record.UpdatedAt.UnixMilli() })).
		SetExpression("payload_json", conversationToolUpdateCase("payload_json", records, func(record agentpersistence.ConversationToolExecution) any { return payloads[record.Call.ID] })).
		Where(query.And(executionScope(claim, step), query.Or(matches...))).Build()
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != int64(len(records)) {
		return conversationError("conflict", "revision_conflict")
	}
	return nil
}
