package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

func validConversationAuthorizationEpoch(value string) bool {
	return value == "" || len(value) == 64 && personalMemoryKey(value)
}

// AdmitConversationInput records the exact successful current-authorization
// evaluation that released one frozen input revision to a Model Effect. The
// epoch is a physical recovery/CAS field; it is not hidden inside payload JSON.
func (s *ConversationStore) AdmitConversationInput(ctx context.Context, claim agentpersistence.ConversationClaim, step int, inputRevision int64, authorizationEpoch string) (bool, error) {
	authorizationEpoch = strings.TrimSpace(authorizationEpoch)
	if step < -1 || step >= 256 || inputRevision != conversationContextInputRevision || authorizationEpoch == "" || !validConversationAuthorizationEpoch(authorizationEpoch) {
		return false, conversationError("bad_request", "input_admission_invalid")
	}
	if changed, supported, err := s.admitConversationInputAtomically(ctx, claim, step, inputRevision, authorizationEpoch); supported {
		return changed, err
	}
	changed := false
	err := s.claimedRunTransaction(ctx, func(tx *sql.Tx) error {
		row, err := s.lockedClaimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		predicate := query.And(executionScope(claim, step), query.Equal("input_revision", inputRevision))
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationStepInputTable).
			Columns("input_status", "authorization_epoch", "invalidated_code").Where(predicate).Build()
		if err != nil {
			return err
		}
		var status, existingEpoch, invalidatedCode string
		if err = tx.QueryRowContext(ctx, statement, args...).Scan(&status, &existingEpoch, &invalidatedCode); err == sql.ErrNoRows {
			return conversationError("conflict", "input_snapshot_missing")
		} else if err != nil {
			return err
		}
		if status == "invalidated" {
			return conversationError("conflict", "input_invalidated")
		}
		if status != "frozen" || invalidatedCode != "" {
			return conversationError("conflict", "input_projection_drift")
		}
		if existingEpoch == authorizationEpoch {
			return nil
		}
		statement, args, err = query.NewUpdateBuilder(s.store.Renderer(), conversationStepInputTable).
			Set("authorization_epoch", authorizationEpoch).
			Where(query.And(predicate, query.Equal("input_status", "frozen"), query.Equal("authorization_epoch", existingEpoch))).Build()
		if err = conversationCAS(ctx, tx, statement, args, err); err != nil {
			return fmt.Errorf("admit Conversation input revision: %w", err)
		}
		old := row
		if err = s.event(ctx, tx, &row, "context.input_admitted", map[string]any{
			"attempt": row.Run.Attempt, "step": step, "input_revision": inputRevision, "authorization_epoch": authorizationEpoch,
		}); err != nil {
			return err
		}
		if err = s.saveRun(ctx, tx, row, old); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

func (s *ConversationStore) admitConversationInputAtomically(ctx context.Context, claim agentpersistence.ConversationClaim, step int, inputRevision int64, authorizationEpoch string) (bool, bool, error) {
	if s == nil || s.store == nil || s.store.DatabaseEngine() == nil {
		return false, false, nil
	}
	now := time.Now().UTC()
	event := agentsdk.ConversationEvent{
		RunID: claim.Run.ID, Type: "context.input_admitted", CreatedAt: now,
		Data: map[string]any{
			"attempt": claim.Run.Attempt, "step": step, "input_revision": inputRevision, "authorization_epoch": authorizationEpoch,
		},
	}
	payload, err := marshalDurableJSON(event)
	if err != nil {
		return false, true, fmt.Errorf("encode Conversation input admission event: %w", err)
	}
	result, err := s.store.DatabaseEngine().CommitConversationInputAdmission(ctx, s.store.Database(), s.store.Renderer(), agentdriver.ConversationInputAdmissionPlan{
		RunTable: agentRunTable, InputTable: conversationStepInputTable, ItemTable: conversationItemTable,
		RunKind: agentRunKindConversation, ScopeKey: conversationRunScopeKey(claim.Authority, claim.Run.ConversationID), OwnerKey: conversationOwner(claim.Authority),
		ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, RunStatus: "running", LeaseOwner: claim.Owner,
		Fence: claim.Fence, LeaseValidAfter: now.UnixMilli(), ExpectedAttempt: claim.Run.Attempt, Step: step,
		InputRevision: inputRevision, InputFrozenStatus: "frozen", AuthorizationEpoch: authorizationEpoch,
		EventItemKind: conversationItemRunEvent, EventPayloadJSON: string(payload), OccurredAt: now.UnixMilli(),
	})
	if err != nil || !result.Supported {
		return false, result.Supported, err
	}
	switch result.Outcome {
	case agentdriver.ConversationInputAdmissionApplied:
		return true, true, nil
	case agentdriver.ConversationInputAdmissionReplayed:
		return false, true, nil
	case agentdriver.ConversationInputAdmissionLeaseLost:
		return false, true, conversationError("conflict", "lease_lost")
	case agentdriver.ConversationInputAdmissionMissing:
		return false, true, conversationError("conflict", "input_snapshot_missing")
	case agentdriver.ConversationInputAdmissionInvalidated:
		return false, true, conversationError("conflict", "input_invalidated")
	case agentdriver.ConversationInputAdmissionDrift:
		return false, true, conversationError("conflict", "input_projection_drift")
	default:
		return false, true, conversationError("conflict", "input_admission_conflict")
	}
}

// InvalidateConversationInput durably closes one frozen input revision after
// current authorization rejects one of its sources or capabilities. The
// immutable request bytes are retained for audit; recovery consults these
// physical fields before decoding or reusing them.
func (s *ConversationStore) InvalidateConversationInput(ctx context.Context, claim agentpersistence.ConversationClaim, step int, inputRevision int64, code string) (bool, error) {
	code = strings.TrimSpace(code)
	if step < -1 || step >= 256 || inputRevision != conversationContextInputRevision || !personalMemoryKey(code) || len(code) > 128 {
		return false, conversationError("bad_request", "input_invalidation_invalid")
	}
	changed := false
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		predicate := query.And(executionScope(claim, step), query.Equal("input_revision", inputRevision))
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationStepInputTable).
			Columns("input_status", "invalidated_code").Where(predicate).Build()
		if err != nil {
			return err
		}
		var status, existingCode string
		if err = tx.QueryRowContext(ctx, statement, args...).Scan(&status, &existingCode); err == sql.ErrNoRows {
			return conversationError("conflict", "input_snapshot_missing")
		} else if err != nil {
			return err
		}
		if status == "invalidated" {
			if existingCode == code {
				return nil
			}
			return conversationError("conflict", "input_invalidation_conflict")
		}
		if status != "frozen" || existingCode != "" {
			return conversationError("conflict", "input_projection_drift")
		}
		invalidatedAt := time.Now().UTC().UnixMilli()
		statement, args, err = query.NewUpdateBuilder(s.store.Renderer(), conversationStepInputTable).
			Set("input_status", "invalidated").Set("invalidated_code", code).Set("invalidated_at", invalidatedAt).
			Where(query.And(predicate, query.Equal("input_status", "frozen"), query.Equal("invalidated_code", ""))).Build()
		if err = conversationCAS(ctx, tx, statement, args, err); err != nil {
			return fmt.Errorf("invalidate Conversation input revision: %w", err)
		}
		old := row
		if err = s.event(ctx, tx, &row, "context.input_invalidated", map[string]any{
			"attempt": row.Run.Attempt, "step": step, "input_revision": inputRevision, "code": code,
		}); err != nil {
			return err
		}
		if err = s.saveRun(ctx, tx, row, old); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}
