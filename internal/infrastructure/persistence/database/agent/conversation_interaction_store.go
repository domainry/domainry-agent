package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

const interactionTable = "_agent_conversation_interactions"

var conversationInteractionRecordColumns = []string{
	"conversation_id", "run_id", "step_no", "call_id", "kind", "interaction_id", "runtime_id", "status", "revision",
	"tool_key", "tool_version", "action_key", "attention_key", "attention_scope", "arguments_hash", "definition_hash", "responded_by", "responded_at",
	"response_present", "response_client_id", "response_decision", "response_scope", "response_expected_revision", "expires_at", "created_at", "payload_json",
}

// conversationInteractionPayload contains only the variable user-facing value.
// Identity, lifecycle, approval/CAS and recovery facts are physical columns.
type conversationInteractionPayload struct {
	Operations      []agentsdk.ConversationInteractionOperation `json:"operations,omitempty"`
	AuthorizationID string                                      `json:"authorization_id,omitempty"`
	ApprovedScope   string                                      `json:"approved_scope,omitempty"`
	Question        string                                      `json:"question"`
	Choices         []string                                    `json:"choices,omitempty"`
	Arguments       string                                      `json:"arguments"`
	Answer          string                                      `json:"answer,omitempty"`
	ResponseAnswer  string                                      `json:"response_answer,omitempty"`
}

func conversationInteractionPayloadOf(record persistence.ConversationInteractionRecord) conversationInteractionPayload {
	payload := conversationInteractionPayload{
		Operations: record.Interaction.Operations, AuthorizationID: record.Interaction.AuthorizationID, ApprovedScope: record.Interaction.ApprovedScope,
		Question: record.Interaction.Question, Choices: record.Interaction.Choices, Arguments: record.Interaction.Arguments, Answer: record.Interaction.Answer,
	}
	if record.Response != nil {
		payload.ResponseAnswer = record.Response.Answer
	}
	return payload
}

type conversationInteractionScanner interface {
	Scan(...any) error
}

func scanConversationInteractionRecord(scanner conversationInteractionScanner) (persistence.ConversationInteractionRecord, error) {
	var record persistence.ConversationInteractionRecord
	var payload conversationInteractionPayload
	var conversationID, runID, callID, kind, interactionID, runtimeID, status string
	var toolKey, toolVersion, actionKey, attentionKey, attentionScope, argumentsHash, definitionHash, respondedBy string
	var responseClientID, responseDecision, responseScope string
	var responsePresent bool
	var step, revision, respondedAt, responseExpectedRevision, expiresAt, createdAt int64
	var raw []byte
	if err := scanner.Scan(
		&conversationID, &runID, &step, &callID, &kind, &interactionID, &runtimeID, &status, &revision,
		&toolKey, &toolVersion, &actionKey, &attentionKey, &attentionScope, &argumentsHash, &definitionHash, &respondedBy, &respondedAt,
		&responsePresent, &responseClientID, &responseDecision, &responseScope, &responseExpectedRevision, &expiresAt, &createdAt, &raw,
	); err != nil {
		return record, err
	}
	if err := unmarshalDurableJSON(raw, &payload); err != nil {
		return persistence.ConversationInteractionRecord{}, err
	}
	if conversationID == "" || runID == "" || step < 0 || callID == "" || kind == "" || interactionID == "" || runtimeID == "" || status == "" || revision < 1 ||
		toolKey == "" || toolVersion == "" || actionKey == "" || argumentsHash == "" || definitionHash == "" || createdAt <= 0 || expiresAt < 0 || respondedAt < 0 ||
		(attentionKey == "") != (attentionScope == "") || attentionKey != "" && (!executionText(attentionKey, 96, true) || !executionText(attentionScope, 96, true)) ||
		!responsePresent && (responseClientID != "" || responseDecision != "" || responseScope != "" || responseExpectedRevision != 0 || payload.ResponseAnswer != "") ||
		responsePresent && (responseClientID == "" || responseDecision == "" || responseExpectedRevision < 1) {
		return persistence.ConversationInteractionRecord{}, conversationError("conflict", "interaction_projection_drift")
	}
	i := agentsdk.ConversationInteraction{
		Operations: payload.Operations, AuthorizationID: payload.AuthorizationID, ApprovedScope: payload.ApprovedScope,
		AttentionKey: attentionKey, AttentionScope: attentionScope,
		ID: interactionID, ConversationID: conversationID, RunID: runID, Step: int(step), CallID: callID, Kind: kind, Status: status,
		Question: payload.Question, Choices: payload.Choices, Tool: toolKey, ToolVersion: toolVersion, ActionKey: actionKey,
		Arguments: payload.Arguments, ArgumentsHash: argumentsHash, DefinitionHash: definitionHash, Revision: revision, Answer: payload.Answer,
		RespondedBy: respondedBy, CreatedAt: time.UnixMilli(createdAt).UTC(),
	}
	if expiresAt > 0 {
		i.ExpiresAt = time.UnixMilli(expiresAt).UTC()
	}
	if respondedAt > 0 {
		value := time.UnixMilli(respondedAt).UTC()
		i.RespondedAt = &value
	}
	record.Interaction = i
	if responsePresent {
		record.Response = &agentsdk.ConversationInteractionResponse{
			Scope: responseScope, InteractionID: interactionID, ClientID: responseClientID, ExpectedRevision: responseExpectedRevision,
			Decision: responseDecision, Answer: payload.ResponseAnswer,
		}
	}
	return record, nil
}

func interactionScope(claim persistence.ConversationClaim, step int, callID, kind string) query.Predicate {
	return query.And(executionScope(claim, step), query.Equal("call_key", conversationStringHash(callID)), query.Equal("kind", kind))
}

func (s *ConversationStore) readInteractionRecord(ctx context.Context, db conversationDB, predicate query.Predicate) (persistence.ConversationInteractionRecord, bool, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), interactionTable).Columns(conversationInteractionRecordColumns...).Where(predicate).Build()
	if err != nil {
		return persistence.ConversationInteractionRecord{}, false, err
	}
	out, err := scanConversationInteractionRecord(db.QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ConversationInteractionRecord{}, false, nil
	}
	if err != nil {
		return persistence.ConversationInteractionRecord{}, false, err
	}
	return out, true, nil
}

func (s *ConversationStore) readInteraction(ctx context.Context, db conversationDB, claim persistence.ConversationClaim, step int, callID, kind string) (persistence.ConversationInteractionRecord, bool, error) {
	return s.readInteractionRecord(ctx, db, interactionScope(claim, step, callID, kind))
}

func (s *ConversationStore) writeInteraction(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority, record persistence.ConversationInteractionRecord, insert bool, expectedRevision int64) error {
	i := record.Interaction
	expires := int64(0)
	if !i.ExpiresAt.IsZero() {
		expires = i.ExpiresAt.UnixMilli()
	}
	respondedAt := int64(0)
	if i.RespondedAt != nil {
		respondedAt = i.RespondedAt.UnixMilli()
	}
	responsePresent := record.Response != nil
	responseClientID, responseDecision, responseScope := "", "", ""
	var responseExpectedRevision int64
	if record.Response != nil {
		responseClientID, responseDecision, responseScope = record.Response.ClientID, record.Response.Decision, record.Response.Scope
		responseExpectedRevision = record.Response.ExpectedRevision
	}
	payload, err := marshalDurableJSON(conversationInteractionPayloadOf(record))
	if err != nil {
		return fmt.Errorf("encode Conversation Interaction cold payload %q: %w", i.ID, err)
	}
	if insert {
		q, args, err := query.NewInsertBuilder(s.store.Renderer(), interactionTable).
			Columns("owner_key", "conversation_id", "run_id", "step_no", "call_key", "call_id", "kind", "interaction_id", "runtime_id", "status", "revision", "tool_key", "tool_version", "action_key", "attention_key", "attention_scope", "arguments_hash", "definition_hash", "responded_by", "responded_at", "response_present", "response_client_id", "response_decision", "response_scope", "response_expected_revision", "expires_at", "created_at", "payload_json").
			Values(conversationOwner(a), i.ConversationID, i.RunID, i.Step, conversationStringHash(i.CallID), i.CallID, i.Kind, i.ID, a.RuntimeID, i.Status, i.Revision, i.Tool, i.ToolVersion, i.ActionKey, i.AttentionKey, i.AttentionScope, i.ArgumentsHash, i.DefinitionHash, i.RespondedBy, respondedAt, responsePresent, responseClientID, responseDecision, responseScope, responseExpectedRevision, expires, i.CreatedAt.UnixMilli(), payload).Build()
		return conversationExec(ctx, tx, q, args, err)
	}
	if expectedRevision < 1 {
		return conversationError("bad_request", "interaction_revision_invalid")
	}
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), interactionTable).
		Set("status", i.Status).Set("revision", i.Revision).Set("responded_by", i.RespondedBy).Set("responded_at", respondedAt).
		Set("response_present", responsePresent).Set("response_client_id", responseClientID).Set("response_decision", responseDecision).
		Set("response_scope", responseScope).Set("response_expected_revision", responseExpectedRevision).Set("expires_at", expires).Set("payload_json", payload).
		Where(query.And(conversationScope(a, i.ConversationID), query.Equal("run_id", i.RunID), query.Equal("interaction_id", i.ID), query.Equal("revision", expectedRevision))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

func (s *ConversationStore) ExecutionInteraction(ctx context.Context, claim persistence.ConversationClaim, step int, callID, kind string) (persistence.ConversationInteractionRecord, bool, error) {
	var out persistence.ConversationInteractionRecord
	var found bool
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.claimed(ctx, tx, claim); err != nil {
			return err
		}
		var err error
		out, found, err = s.readInteraction(ctx, tx, claim, step, callID, kind)
		return err
	})
	return out, found, err
}

// VerifyConversationToolConfirmations resolves one execution batch with one
// lease check and one interaction query. It deliberately does not call the
// single-record repository method in a loop.
func (s *ConversationStore) VerifyConversationToolConfirmations(ctx context.Context, requests []agentsdk.ConversationToolRequest) ([]bool, []error, error) {
	verified := make([]bool, len(requests))
	itemErrors := make([]error, len(requests))
	if len(requests) == 0 || len(requests) > 64 {
		return verified, itemErrors, conversationError("bad_request", "confirmation_batch_invalid")
	}
	first := requests[0]
	claim := persistence.ConversationClaim{
		Authority: first.Authority,
		Run:       agentsdk.ConversationRun{ID: first.RunID, ConversationID: first.ConversationID},
		Owner:     first.LeaseOwner,
		Fence:     first.Fence,
	}
	type lookupKey struct {
		step   int
		callID string
	}
	keys := make(map[lookupKey]struct{}, len(requests))
	predicates := make([]query.Predicate, 0, len(requests))
	for _, request := range requests {
		key := lookupKey{step: request.Step, callID: request.Call.ID}
		if !request.Authority.Known || request.Authority != first.Authority || request.ConversationID != first.ConversationID || request.RunID != first.RunID || request.LeaseOwner != first.LeaseOwner || request.Fence != first.Fence || request.Definition.Effect != "write" || request.Call.ID == "" || request.Call.Name != request.Definition.Key || request.Confirmation == nil || request.ConfirmationID == "" {
			return verified, itemErrors, conversationError("bad_request", "confirmation_batch_invalid")
		}
		if _, duplicate := keys[key]; duplicate {
			return verified, itemErrors, conversationError("bad_request", "confirmation_batch_invalid")
		}
		keys[key] = struct{}{}
		predicates = append(predicates, interactionScope(claim, request.Step, request.Call.ID, "confirmation"))
	}
	records := make(map[lookupKey]persistence.ConversationInteractionRecord, len(requests))
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.claimed(ctx, tx, claim); err != nil {
			return err
		}
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), interactionTable).
			Columns(conversationInteractionRecordColumns...).Where(query.Or(predicates...)).Build()
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			record, scanErr := scanConversationInteractionRecord(rows)
			if scanErr != nil {
				return errorsJoinClose(scanErr, rows)
			}
			key := lookupKey{step: record.Interaction.Step, callID: record.Interaction.CallID}
			if _, duplicate := records[key]; duplicate {
				return errorsJoinClose(conversationError("conflict", "interaction_projection_drift"), rows)
			}
			records[key] = record
		}
		return errorsJoinClose(rows.Err(), rows)
	})
	if err != nil {
		return verified, itemErrors, err
	}
	for index, request := range requests {
		record, found := records[lookupKey{step: request.Step, callID: request.Call.ID}]
		if !found {
			continue
		}
		i := record.Interaction
		if i.Kind != "confirmation" || i.Status != "approved" || i.RespondedBy != request.Authority.UserID || i.RespondedAt == nil {
			continue
		}
		expected := agentsdk.ConversationConfirmation{ID: i.ID, UserID: i.RespondedBy, ActionKey: i.ActionKey, ToolVersion: i.ToolVersion, ArgumentsHash: i.ArgumentsHash, ApprovedAt: *i.RespondedAt}
		definitionHash := conversationToolDefinitionHash(request.Definition)
		if definitionHash == "" {
			itemErrors[index] = conversationError("bad_request", "tool_definition_invalid")
			continue
		}
		argumentsHash, hashErr := conversationJSONStringHash(request.Call.Arguments)
		if hashErr != nil {
			itemErrors[index] = fmt.Errorf("hash Conversation Tool confirmation arguments: %w", hashErr)
			continue
		}
		verified[index] = expected == *request.Confirmation && expected.ID == request.ConfirmationID && i.Tool == request.Definition.Key && i.ActionKey == request.Definition.ActionKey && i.ToolVersion == request.Definition.Version && i.DefinitionHash == definitionHash && i.ArgumentsHash == argumentsHash
	}
	return verified, itemErrors, nil
}

// ConversationToolConfirmations restores exact approved receipts for one
// resumed Effect collection with a single SQL read.
func (s *ConversationStore) ConversationToolConfirmations(ctx context.Context, claim persistence.ConversationClaim, step int, callIDs []string) ([]*agentsdk.ConversationConfirmation, []error, error) {
	receipts := make([]*agentsdk.ConversationConfirmation, len(callIDs))
	itemErrors := make([]error, len(callIDs))
	if len(callIDs) == 0 || len(callIDs) > 64 || step < 0 || step >= 256 {
		return receipts, itemErrors, conversationError("bad_request", "confirmation_batch_invalid")
	}
	indexes := make(map[string]int, len(callIDs))
	predicates := make([]query.Predicate, 0, len(callIDs))
	for index, callID := range callIDs {
		if !executionText(callID, 256, true) {
			return receipts, itemErrors, conversationError("bad_request", "confirmation_batch_invalid")
		}
		if _, duplicate := indexes[callID]; duplicate {
			return receipts, itemErrors, conversationError("bad_request", "confirmation_batch_invalid")
		}
		indexes[callID] = index
		predicates = append(predicates, interactionScope(claim, step, callID, "confirmation"))
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.claimed(ctx, tx, claim); err != nil {
			return err
		}
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), interactionTable).
			Columns(conversationInteractionRecordColumns...).Where(query.Or(predicates...)).Build()
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		seen := make(map[string]struct{}, len(callIDs))
		for rows.Next() {
			record, scanErr := scanConversationInteractionRecord(rows)
			if scanErr != nil {
				return errorsJoinClose(scanErr, rows)
			}
			i := record.Interaction
			index, requested := indexes[i.CallID]
			if !requested || i.Step != step || i.Kind != "confirmation" {
				return errorsJoinClose(conversationError("conflict", "interaction_projection_drift"), rows)
			}
			if _, duplicate := seen[i.CallID]; duplicate {
				return errorsJoinClose(conversationError("conflict", "interaction_projection_drift"), rows)
			}
			seen[i.CallID] = struct{}{}
			if i.Status == "approved" && i.RespondedBy == claim.Authority.UserID && i.RespondedAt != nil {
				receipt := agentsdk.ConversationConfirmation{ID: i.ID, UserID: i.RespondedBy, ActionKey: i.ActionKey, ToolVersion: i.ToolVersion, ArgumentsHash: i.ArgumentsHash, ApprovedAt: *i.RespondedAt}
				receipts[index] = &receipt
			}
		}
		return errorsJoinClose(rows.Err(), rows)
	})
	return receipts, itemErrors, err
}

func (s *ConversationStore) WaitExecution(ctx context.Context, claim persistence.ConversationClaim, wait persistence.ConversationWait) (agentsdk.ConversationInteraction, error) {
	var out agentsdk.ConversationInteraction
	attentionPresent := wait.AttentionKey != "" || wait.AttentionScope != ""
	if wait.Kind != "input" && wait.Kind != "confirmation" && wait.Kind != "reconciliation" || !executionText(wait.Question, 4096, true) || len(wait.Choices) > 8 || wait.TTL < 0 || wait.TTL > 7*24*time.Hour ||
		attentionPresent && (!executionText(wait.AttentionKey, 96, true) || !executionText(wait.AttentionScope, 96, true)) {
		return out, conversationError("bad_request", "interaction_invalid")
	}
	for _, choice := range wait.Choices {
		if !executionText(choice, 512, true) {
			return out, conversationError("bad_request", "interaction_invalid")
		}
	}
	committed, found, err := s.LoadCommittedState(ctx, enterpriseconversation.RunNamespace, enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID), harness.RunID(claim.Run.ID))
	if err != nil {
		return out, err
	}
	if !found || committed.Fence.Owner != claim.Owner || committed.Fence.Token != claim.Fence {
		return out, harness.ErrFenceRejected
	}
	kernel := harness.NewStateMachineKernel()
	if committed.State.Status() == harness.RunStateQueued {
		decision, startErr := kernel.Advance(committed.State, harness.StartSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: max(time.Now().UTC().UnixMilli(), committed.State.UpdatedAtUnixMilli())})
		if startErr != nil {
			return out, startErr
		}
		if _, startErr = s.CommitDecision(ctx, harness.CommitRequest{
			RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID),
			ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: decision,
		}); startErr != nil {
			return out, startErr
		}
		committed.State, committed.Revision = decision.Transition.After, decision.Transition.After.Sequence()
	}
	reason := harness.WaitStateInteraction
	if wait.Kind == "confirmation" {
		reason = harness.WaitStateConfirmation
	} else if wait.Kind == "reconciliation" {
		reason = harness.WaitStateReconciliation
	}
	projection := enterpriseconversation.InteractionWaitProjection{
		Scope: enterpriseconversation.InteractionProjectionScope{Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, LeaseOwner: claim.Owner, Fence: claim.Fence},
		Step:  wait.Step, CallID: wait.CallID, Kind: wait.Kind, Question: wait.Question,
		AttentionKey: wait.AttentionKey, AttentionScope: wait.AttentionScope, Choices: append([]string(nil), wait.Choices...),
		OperationCallIDs: append([]string(nil), wait.OperationCallIDs...), TTLMillis: wait.TTL.Milliseconds(),
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.InteractionWaitProjectionContract, 1, projection)
	if err != nil {
		return out, err
	}
	decision, err := kernel.Advance(committed.State, harness.WaitSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: max(time.Now().UTC().UnixMilli(), committed.State.UpdatedAtUnixMilli()), Reason: reason})
	if err != nil {
		return out, err
	}
	_, err = s.CommitDecision(ctx, harness.CommitRequest{
		RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID),
		ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: decision,
		Projections: []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.InteractionProjectionHandlerKey, IdempotencyKey: claim.Run.ID + ":interaction:wait:" + string(payload.Digest()), Payload: payload}},
	})
	if err != nil {
		return out, err
	}
	record, found, err := s.readInteraction(ctx, s.store.Database(), claim, wait.Step, wait.CallID, wait.Kind)
	if err != nil {
		return out, err
	}
	if !found {
		return out, conversationError("conflict", "interaction_projection_missing")
	}
	return record.Interaction, nil
}

func (s *ConversationStore) waitExecution(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim, wait persistence.ConversationWait) (agentsdk.ConversationInteraction, error) {
	var out agentsdk.ConversationInteraction
	old, err := s.claimed(ctx, tx, claim)
	if err != nil {
		return out, err
	}
	var step persistence.ConversationExecutionStep
	found, err := s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, wait.Step), &step)
	if err != nil {
		return out, err
	}
	if !found || step.Result == nil {
		return out, conversationError("conflict", "step_incomplete")
	}
	var call agentsdk.ConversationToolCall
	var nested *persistence.ConversationToolExecution
	selectedIndex := -1
	for index, candidate := range step.Result.Message.ToolCalls {
		if candidate.ID == wait.CallID {
			selectedIndex = index
			break
		}
	}
	if selectedIndex >= 0 {
		call = step.Result.Message.ToolCalls[selectedIndex]
		for index := 0; index < selectedIndex; index++ {
			candidate := step.Result.Message.ToolCalls[index]
			var previous persistence.ConversationToolExecution
			found, err = s.readExecutionTool(ctx, tx, claim, wait.Step, candidate.ID, &previous)
			if err != nil {
				return out, err
			}
			if !found || previous.State != "completed" {
				return out, conversationError("conflict", "previous_tool_incomplete")
			}
		}
	}
	if call.ID == "" {
		var child persistence.ConversationToolExecution
		found, err = s.readExecutionTool(ctx, tx, claim, wait.Step, wait.CallID, &child)
		if err != nil {
			return out, err
		}
		if !found || child.ParentCallID == "" {
			return out, conversationError("not_found", "tool_call_not_found")
		}
		call = child.Call
		nested = &child
	}
	var definition agentsdk.ConversationToolDefinition
	for _, candidate := range step.Input.Tools {
		if candidate.Key == call.Name {
			definition = candidate
			break
		}
	}
	if definition.Key == "" {
		return out, conversationError("conflict", "tool_definition_missing")
	}
	definitionHash := conversationToolDefinitionHash(definition)
	if definitionHash == "" {
		return out, conversationError("conflict", "tool_definition_invalid")
	}
	operations := []agentsdk.ConversationInteractionOperation{}
	if nested == nil {
		operations, err = frozenConfirmationOperations(step, wait)
		if err != nil {
			return out, err
		}
	}
	var execution persistence.ConversationToolExecution
	exists, err := s.readExecutionTool(ctx, tx, claim, wait.Step, call.ID, &execution)
	if err != nil {
		return out, err
	}
	if wait.Kind == "reconciliation" {
		if !exists || execution.State != "uncertain" {
			return out, conversationError("conflict", "interaction_invalid")
		}
	} else if exists && (nested == nil || execution.State != "queued") {
		return out, conversationError("conflict", "tool_already_started")
	}
	record, found, err := s.readInteraction(ctx, tx, claim, wait.Step, call.ID, wait.Kind)
	if err != nil {
		return out, err
	}
	expectedRevision := record.Interaction.Revision
	now := time.Now().UTC()
	if !found {
		expires := time.Time{}
		if wait.Kind != "reconciliation" {
			ttl := wait.TTL
			if ttl == 0 {
				ttl = 24 * time.Hour
			}
			expires = now.Add(ttl)
		}
		argumentsHash, hashErr := conversationJSONStringHash(call.Arguments)
		if hashErr != nil {
			return out, fmt.Errorf("hash Conversation Interaction arguments: %w", hashErr)
		}
		record.Interaction = agentsdk.ConversationInteraction{
			ID: conversationID("cint_"), ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: wait.Step, CallID: call.ID,
			Kind: wait.Kind, Status: "pending", Question: wait.Question, AttentionKey: wait.AttentionKey, AttentionScope: wait.AttentionScope,
			Choices: wait.Choices, Tool: call.Name, ToolVersion: definition.Version, ActionKey: definition.ActionKey, Arguments: call.Arguments,
			ArgumentsHash: argumentsHash, DefinitionHash: definitionHash, Revision: 1, CreatedAt: now, ExpiresAt: expires,
		}
		record.Interaction.Operations = operations
	} else if record.Interaction.AttentionKey != wait.AttentionKey || record.Interaction.AttentionScope != wait.AttentionScope {
		return out, conversationError("conflict", "interaction_closed")
	} else if wait.Kind == "reconciliation" && record.Interaction.Kind == "reconciliation" && record.Interaction.Status == "cancelled" {
		record.Interaction.Status = "pending"
		record.Interaction.Revision++
	} else if record.Interaction.Kind != wait.Kind || record.Interaction.Status != "pending" {
		return out, conversationError("conflict", "interaction_closed")
	}
	if err = s.writeInteraction(ctx, tx, claim.Authority, record, !found, expectedRevision); err != nil {
		return out, err
	}
	v := old
	v.Run.Interaction = &record.Interaction
	v.Run.Status = map[string]string{"input": "waiting_user", "confirmation": "waiting_confirmation", "reconciliation": "needs_reconciliation"}[wait.Kind]
	v.Run.ErrorCode = ""
	v.Owner, v.Expires = "", 0
	v.Fence++
	parentCallID, dispatchIndex := "", 0
	if nested != nil {
		parentCallID, dispatchIndex = nested.ParentCallID, nested.DispatchIndex
	}
	errorCode := ""
	if wait.Kind == "reconciliation" && execution.Result != nil {
		errorCode = execution.Result.ErrorCode
	}
	if err = s.event(ctx, tx, &v, "tool.waiting", map[string]any{"step": wait.Step, "call_id": call.ID, "status": v.Run.Status, "effect": definition.Effect, "error_code": errorCode, "attempt": v.Run.Attempt, "parent_call_id": parentCallID, "dispatch_index": dispatchIndex}); err != nil {
		return out, err
	}
	if err = s.event(ctx, tx, &v, "run."+v.Run.Status, map[string]any{"interaction": record.Interaction, "attempt": v.Run.Attempt}); err != nil {
		return out, err
	}
	if err = s.recordConversationFollowUpWaiting(ctx, tx, v.Run, claim.Authority, record.Interaction, now); err != nil {
		return out, err
	}
	out = record.Interaction
	return out, s.saveRun(ctx, tx, v, old)
}

func (s *ConversationStore) RespondExecution(ctx context.Context, id, runID string, response agentsdk.ConversationInteractionResponse, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	var out agentsdk.ConversationRun
	if response.Scope != "" && (response.Scope != "listed_operations" || response.Decision != "approve") {
		return out, conversationError("bad_request", "interaction_scope_invalid")
	}
	if response.ExpectedRevision < 1 || !executionText(response.ClientID, 96, true) || !executionText(response.InteractionID, 96, true) || !executionText(response.Answer, 16384, false) {
		return out, conversationError("bad_request", "interaction_response_invalid")
	}
	row, rowErr := s.runRow(ctx, s.store.Database(), id, runID, a)
	if rowErr != nil {
		return out, rowErr
	}
	if row.Run.Interaction != nil && row.Run.Interaction.ID == response.InteractionID && row.Run.Interaction.Status == "pending" {
		return s.commitInteractionResponse(ctx, row, response, a)
	}
	expired := false
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = s.respondExecution(ctx, tx, id, runID, response, a)
		var coded *agentsdk.Error
		if !errors.As(err, &coded) || coded.Code != "agent.conversation.interaction_expired" {
			return err
		}
		c, loadErr := s.get(ctx, tx, id, a)
		if loadErr != nil {
			return loadErr
		}
		old, loadErr := s.runRow(ctx, tx, id, runID, a)
		if loadErr != nil {
			return loadErr
		}
		record, found, loadErr := s.readInteractionRecord(ctx, tx, query.And(conversationScope(a, id), query.Equal("run_id", runID), query.Equal("interaction_id", response.InteractionID)))
		if loadErr != nil {
			return loadErr
		}
		if !found {
			return conversationError("not_found", "interaction_not_found")
		}
		if loadErr = s.expireInteraction(ctx, tx, old, c, record); loadErr != nil {
			return loadErr
		}
		expired = true
		out = old.Run
		return nil
	})
	if err == nil && expired {
		err = conversationError("conflict", "interaction_expired")
	}
	return out, err
}

func (s *ConversationStore) commitInteractionResponse(ctx context.Context, row conversationRunRow, response agentsdk.ConversationInteractionResponse, actor agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	i := row.Run.Interaction
	if i == nil || i.ID != response.InteractionID || i.Status != "pending" {
		return agentsdk.ConversationRun{}, conversationError("conflict", "interaction_closed")
	}
	scopeKey := enterpriseconversation.RunScopeKey(row.Authority, row.Run.ConversationID)
	committed, found, err := s.LoadCommittedState(ctx, enterpriseconversation.RunNamespace, scopeKey, harness.RunID(row.Run.ID))
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if !found || committed.State.Status() != harness.RunStateWaiting {
		return agentsdk.ConversationRun{}, conversationError("conflict", "interaction_kernel_state_changed")
	}
	now := time.Now().UTC()
	if !i.ExpiresAt.IsZero() && !i.ExpiresAt.After(now) {
		failure, failureErr := harness.NewEffectFailure(harness.FailureClassTerminal, "interaction_expired")
		if failureErr != nil {
			return agentsdk.ConversationRun{}, failureErr
		}
		decision, decisionErr := harness.NewStateMachineKernel().Advance(committed.State, harness.FailSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: max(now.UnixMilli(), committed.State.UpdatedAtUnixMilli()), Cause: failure})
		if decisionErr != nil {
			return agentsdk.ConversationRun{}, decisionErr
		}
		projection := enterpriseconversation.InteractionExpireProjection{
			Scope:         enterpriseconversation.InteractionProjectionScope{Authority: row.Authority, ConversationID: row.Run.ConversationID, RunID: row.Run.ID},
			InteractionID: i.ID, ExpectedRevision: i.Revision, ExpectedExpiresAt: i.ExpiresAt,
		}
		payload, freezeErr := harness.FreezeInputSnapshot(enterpriseconversation.InteractionExpireProjectionContract, 1, projection)
		if freezeErr != nil {
			return agentsdk.ConversationRun{}, freezeErr
		}
		_, commitErr := s.CommitDecision(ctx, harness.CommitRequest{
			RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: scopeKey, ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: decision,
			Projections: []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.InteractionProjectionHandlerKey, IdempotencyKey: row.Run.ID + ":interaction:expire:" + i.ID, Payload: payload}},
		})
		if commitErr != nil {
			return agentsdk.ConversationRun{}, commitErr
		}
		return agentsdk.ConversationRun{}, conversationError("conflict", "interaction_expired")
	}
	projection := enterpriseconversation.InteractionRespondProjection{
		Scope:    enterpriseconversation.InteractionProjectionScope{Authority: row.Authority, ConversationID: row.Run.ConversationID, RunID: row.Run.ID},
		Response: response, Actor: actor,
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.InteractionRespondProjectionContract, 1, projection)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	reason := harness.WaitStateInteraction
	if i.Kind == "confirmation" {
		reason = harness.WaitStateConfirmation
	} else if i.Kind == "reconciliation" {
		reason = harness.WaitStateReconciliation
	}
	var signal harness.Signal = harness.ResumeSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: max(now.UnixMilli(), committed.State.UpdatedAtUnixMilli()), Reason: reason}
	if response.Decision == "reject" {
		failure, failureErr := harness.NewEffectFailure(harness.FailureClassCanceled, "interaction_rejected")
		if failureErr != nil {
			return agentsdk.ConversationRun{}, failureErr
		}
		occurredAt := max(now.UnixMilli(), committed.State.UpdatedAtUnixMilli())
		cancellation, cancellationErr := harness.NewCancellationCause(harness.CancellationKindPolicyAbort, occurredAt)
		if cancellationErr != nil {
			return agentsdk.ConversationRun{}, cancellationErr
		}
		signal = harness.CancelSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: occurredAt, Cause: failure, Cancellation: cancellation}
	}
	decision, err := harness.NewStateMachineKernel().Advance(committed.State, signal)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	_, err = s.CommitDecision(ctx, harness.CommitRequest{
		RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: scopeKey, ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: decision,
		Projections: []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.InteractionProjectionHandlerKey, IdempotencyKey: row.Run.ID + ":interaction:respond:" + response.ClientID, Payload: payload}},
	})
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	return s.Run(ctx, row.Run.ConversationID, row.Run.ID, actor)
}

func (s *ConversationStore) respondExecution(ctx context.Context, tx *sql.Tx, id, runID string, response agentsdk.ConversationInteractionResponse, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	var out agentsdk.ConversationRun
	c, err := s.get(ctx, tx, id, a)
	if err != nil {
		return out, err
	}
	old, err := s.runRow(ctx, tx, id, runID, a)
	if err != nil {
		return out, err
	}
	record, found, err := s.readInteractionRecord(ctx, tx, query.And(conversationScope(a, id), query.Equal("run_id", runID), query.Equal("interaction_id", response.InteractionID)))
	if err != nil {
		return out, err
	}
	if !found {
		return out, conversationError("not_found", "interaction_not_found")
	}
	if record.Response != nil {
		equal, compareErr := conversationValuesEqual(record.Response, response)
		if compareErr != nil {
			return out, fmt.Errorf("compare Conversation Interaction response: %w", compareErr)
		}
		if !equal {
			return out, conversationError("conflict", "interaction_response_conflict")
		}
		out = old.Run
		return out, nil
	}
	i := &record.Interaction
	if i.Status != "pending" || old.Run.Interaction == nil || old.Run.Interaction.ID != i.ID || !old.Run.Waiting() || old.Run.BackgroundTask == nil && c.ActiveRunID != runID {
		return out, conversationError("conflict", "interaction_closed")
	}
	if i.Revision != response.ExpectedRevision {
		return out, conversationError("conflict", "revision_conflict")
	}
	now := time.Now().UTC()
	if !i.ExpiresAt.IsZero() && !i.ExpiresAt.After(now) {
		return out, conversationError("conflict", "interaction_expired")
	}
	if c.Archived {
		return out, conversationError("conflict", "archived")
	}
	status := ""
	if i.Kind == "input" && response.Decision == "answer" && strings.TrimSpace(response.Answer) != "" {
		status = "answered"
	} else if i.Kind == "confirmation" && response.Answer == "" {
		status = map[string]string{"approve": "approved", "reject": "rejected"}[response.Decision]
	}
	if status == "" {
		return out, conversationError("bad_request", "interaction_response_invalid")
	}
	if status != "rejected" {
		if err = s.checkConversationQueueCapacity(ctx, tx, a); err != nil {
			return out, err
		}
	}
	i.Status, i.Answer, i.RespondedBy, i.RespondedAt = status, response.Answer, a.UserID, &now
	if response.Scope == "listed_operations" {
		if err = s.approveListedOperations(ctx, tx, old, i); err != nil {
			return out, err
		}
	}
	i.Revision++
	record.Response = &response
	if err = s.writeInteraction(ctx, tx, a, record, false, response.ExpectedRevision); err != nil {
		return out, err
	}
	content := response.Answer
	if i.Kind == "confirmation" {
		content = confirmationResponseMessage(*i, response)
	}
	message := agentsdk.ConversationMessage{ID: conversationID("msg_"), ConversationID: id, RunID: runID, InteractionID: i.ID, Seq: c.LastSeq + 1, Role: "user", Content: content, CreatedAt: now}
	if old.Run.BackgroundTask != nil {
		message.BackgroundTaskID = old.Run.BackgroundTask.TaskID
	}
	if err = s.insertMessage(ctx, tx, message, a); err != nil {
		return out, err
	}
	v := old
	v.Run.Interaction = i
	v.Authority = a
	v.Run.LastInputSeq = message.Seq
	v.Run.Status, v.Run.ErrorCode = "queued", ""
	v.Run.DraftText, v.Run.DraftBytes = "", 0
	v.Owner, v.Expires = "", 0
	v.Fence++
	c.LastSeq = message.Seq
	if status == "rejected" {
		v.Run.Status, v.Run.ErrorCode = "cancelled", "interaction_rejected"
		if c.ActiveRunID == runID {
			c.ActiveRunID = ""
		}
	}
	if err = s.save(ctx, tx, c, c.Revision, a); err != nil {
		return out, err
	}
	if err = s.event(ctx, tx, &v, "interaction.responded", map[string]any{"interaction": *i, "message_id": message.ID, "message_seq": message.Seq}); err != nil {
		return out, err
	}
	if err = s.event(ctx, tx, &v, "run."+v.Run.Status, map[string]any{"attempt": v.Run.Attempt, "draft_reset": true, "error_code": v.Run.ErrorCode}); err != nil {
		return out, err
	}
	out = v.Run
	return out, s.saveRun(ctx, tx, v, old)
}

func (s *ConversationStore) closeRunInteraction(ctx context.Context, tx *sql.Tx, row *conversationRunRow, status string) error {
	i := row.Run.Interaction
	if i == nil || i.Status != "pending" && !(status == "resolved" && i.Kind == "reconciliation" && i.Status == "cancelled") {
		return nil
	}
	record, found, err := s.readInteraction(ctx, tx, persistence.ConversationClaim{Authority: row.Authority, Run: row.Run}, i.Step, i.CallID, i.Kind)
	if err != nil {
		return err
	}
	if !found || record.Interaction.Status != i.Status {
		return conversationError("conflict", "interaction_closed")
	}
	expectedRevision := record.Interaction.Revision
	record.Interaction.Status = status
	record.Interaction.Revision++
	row.Run.Interaction = &record.Interaction
	if err = s.writeInteraction(ctx, tx, row.Authority, record, false, expectedRevision); err != nil {
		return err
	}
	return s.event(ctx, tx, row, "interaction."+status, map[string]any{"interaction": record.Interaction})
}

func (s *ConversationStore) expireInteraction(ctx context.Context, tx *sql.Tx, old conversationRunRow, c agentsdk.Conversation, record persistence.ConversationInteractionRecord) error {
	if record.Interaction.Status != "pending" || old.Run.Interaction == nil || old.Run.Interaction.ID != record.Interaction.ID || !old.Run.Waiting() {
		return nil
	}
	v := old
	if err := s.closeRunInteraction(ctx, tx, &v, "expired"); err != nil {
		return err
	}
	v.Run.Status, v.Run.ErrorCode = "failed", "interaction_expired"
	v.Owner, v.Expires = "", 0
	v.Fence++
	if c.ActiveRunID == v.Run.ID {
		c.ActiveRunID = ""
		if err := s.save(ctx, tx, c, c.Revision, v.Authority); err != nil {
			return err
		}
	}
	if err := s.event(ctx, tx, &v, "run.failed", map[string]any{"attempt": v.Run.Attempt, "error_code": v.Run.ErrorCode}); err != nil {
		return err
	}
	return s.saveRun(ctx, tx, v, old)
}

func (s *ConversationStore) expireProjectedInteraction(ctx context.Context, tx *sql.Tx, projection enterpriseconversation.InteractionExpireProjection) error {
	c, err := s.get(ctx, tx, projection.Scope.ConversationID, projection.Scope.Authority)
	if err != nil {
		return err
	}
	old, err := s.runRow(ctx, tx, projection.Scope.ConversationID, projection.Scope.RunID, projection.Scope.Authority)
	if err != nil {
		return err
	}
	record, found, err := s.readInteractionRecord(ctx, tx, query.And(
		conversationScope(projection.Scope.Authority, projection.Scope.ConversationID),
		query.Equal("run_id", projection.Scope.RunID), query.Equal("interaction_id", projection.InteractionID),
	))
	if err != nil {
		return err
	}
	i := record.Interaction
	if !found || i.Status != "pending" || i.Revision != projection.ExpectedRevision || !i.ExpiresAt.Equal(projection.ExpectedExpiresAt) || i.ExpiresAt.After(time.Now()) ||
		old.Run.Interaction == nil || old.Run.Interaction.ID != i.ID || !old.Run.Waiting() {
		return conversationError("conflict", "interaction_expiry_changed")
	}
	return s.expireInteraction(ctx, tx, old, c, record)
}

func (s *ConversationStore) ExpireInteractions(ctx context.Context, runtimeID string, limit int) (int, error) {
	if runtimeID == "" || limit < 1 || limit > 100 {
		return 0, conversationError("bad_request", "query_invalid")
	}
	now := time.Now().UTC()
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), interactionTable).Columns("owner_key", "conversation_id", "run_id", "interaction_id", "revision", "expires_at").Where(query.And(query.Equal("runtime_id", runtimeID), query.Equal("status", "pending"), query.GreaterThan("expires_at", 0), query.LessThanOrEqual("expires_at", now.UnixMilli()))).OrderBy(query.Ascending("expires_at")).Limit(limit).Build()
	if err != nil {
		return 0, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		owner, conversation, run, interaction string
		revision, expires                     int64
	}
	items := []candidate{}
	for rows.Next() {
		var item candidate
		if err = rows.Scan(&item.owner, &item.conversation, &item.run, &item.interaction, &item.revision, &item.expires); err != nil {
			break
		}
		items = append(items, item)
	}
	if err == nil {
		err = rows.Err()
	}
	err = errorsJoinClose(err, rows) // Release SQLite's connection before opening transactions.
	if err != nil {
		return 0, err
	}
	count := 0
	kernel := harness.NewStateMachineKernel()
	for _, item := range items {
		statement, statementArgs, buildErr := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("owner_key", item.owner), query.Equal("conversation_id", item.conversation), query.Equal("run_id", item.run), query.Equal("runtime_id", runtimeID))).Build()
		if buildErr != nil {
			return count, buildErr
		}
		row, loadErr := scanConversationRun(s.store.Database().QueryRowContext(ctx, statement, statementArgs...))
		if errors.Is(loadErr, sql.ErrNoRows) {
			continue
		}
		if loadErr != nil {
			return count, loadErr
		}
		i := row.Run.Interaction
		if i == nil || i.ID != item.interaction || i.Revision != item.revision || i.Status != "pending" || i.ExpiresAt.UnixMilli() != item.expires || i.ExpiresAt.After(now) || !row.Run.Waiting() {
			continue
		}
		scopeKey := enterpriseconversation.RunScopeKey(row.Authority, item.conversation)
		committed, found, loadErr := s.LoadCommittedState(ctx, enterpriseconversation.RunNamespace, scopeKey, harness.RunID(item.run))
		if loadErr != nil {
			return count, loadErr
		}
		if !found || committed.State.Status() != harness.RunStateWaiting {
			return count, conversationError("conflict", "interaction_kernel_state_changed")
		}
		failure, failureErr := harness.NewEffectFailure(harness.FailureClassTerminal, "interaction_expired")
		if failureErr != nil {
			return count, failureErr
		}
		decision, decisionErr := kernel.Advance(committed.State, harness.FailSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: max(now.UnixMilli(), committed.State.UpdatedAtUnixMilli()), Cause: failure})
		if decisionErr != nil {
			return count, decisionErr
		}
		projection := enterpriseconversation.InteractionExpireProjection{
			Scope:         enterpriseconversation.InteractionProjectionScope{Authority: row.Authority, ConversationID: item.conversation, RunID: item.run},
			InteractionID: item.interaction, ExpectedRevision: item.revision, ExpectedExpiresAt: time.UnixMilli(item.expires).UTC(),
		}
		payload, freezeErr := harness.FreezeInputSnapshot(enterpriseconversation.InteractionExpireProjectionContract, 1, projection)
		if freezeErr != nil {
			return count, freezeErr
		}
		_, err = s.CommitDecision(ctx, harness.CommitRequest{
			RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: scopeKey, ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: decision,
			Projections: []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.InteractionProjectionHandlerKey, IdempotencyKey: item.run + ":interaction:expire:" + item.interaction, Payload: payload}},
		})
		if err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

var _ persistence.ConversationInteractionRepository = (*ConversationStore)(nil)
