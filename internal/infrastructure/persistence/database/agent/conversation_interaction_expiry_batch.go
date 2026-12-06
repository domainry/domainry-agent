package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type conversationInteractionExpiryCandidate struct {
	owner, conversationID, runID, interactionID string
	revision, expiresAt                         int64
}

func (candidate conversationInteractionExpiryCandidate) runKey() string {
	return candidate.owner + "\x00" + candidate.conversationID + "\x00" + candidate.runID
}

type conversationInteractionExpiryRun struct {
	candidate conversationInteractionExpiryCandidate
	row       conversationRunRow
	committed harness.CommittedState
}

// conversationInteractionExpiryCandidateBatch preserves the collection
// boundary from the expiry index through Kernel transition compilation. It
// performs one candidate read, one Run read and one committed-state read for
// any supported batch size; its loops only validate already-loaded values.
type conversationInteractionExpiryCandidateBatch struct {
	store     *ConversationStore
	runtimeID string
	limit     int
	now       time.Time
	kernel    *harness.StateMachineKernel
}

func newConversationInteractionExpiryCandidateBatch(store *ConversationStore, runtimeID string, limit int, now time.Time) (*conversationInteractionExpiryCandidateBatch, error) {
	if store == nil || store.store == nil || store.harnessCommits == nil {
		return nil, fmt.Errorf("Conversation Interaction expiry repository is unavailable")
	}
	if store.harnessCommitErr != nil {
		return nil, fmt.Errorf("initialize Conversation Interaction expiry repository: %w", store.harnessCommitErr)
	}
	if runtimeID == "" || limit < 1 || limit > 100 || now.IsZero() {
		return nil, conversationError("bad_request", "query_invalid")
	}
	return &conversationInteractionExpiryCandidateBatch{
		store: store, runtimeID: runtimeID, limit: limit, now: now.UTC(), kernel: harness.NewStateMachineKernel(),
	}, nil
}

func (batch *conversationInteractionExpiryCandidateBatch) CommitRequests(ctx context.Context) (requests []harness.CommitRequest, returnErr error) {
	tx, err := batch.store.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin expired Conversation Interaction batch read: %w", err)
	}
	defer rollbackSQLTransaction(tx, "expired Conversation Interaction batch read", &returnErr)

	candidates, err := batch.loadCandidates(ctx, tx)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		if err = tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit empty expired Conversation Interaction batch read: %w", err)
		}
		return []harness.CommitRequest{}, nil
	}
	runs, err := batch.loadRuns(ctx, tx, candidates)
	if err != nil {
		return nil, err
	}
	if len(runs) > 0 {
		if err = batch.loadCommittedStates(ctx, tx, runs); err != nil {
			return nil, err
		}
	}
	requests, err = batch.compileCommitRequests(runs)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit expired Conversation Interaction batch read: %w", err)
	}
	return requests, nil
}

func (batch *conversationInteractionExpiryCandidateBatch) loadCandidates(ctx context.Context, tx *sql.Tx) ([]conversationInteractionExpiryCandidate, error) {
	statement, args, err := query.NewSelectBuilder(batch.store.store.Renderer(), interactionTable).
		Columns("owner_key", "conversation_id", "run_id", "interaction_id", "revision", "expires_at").
		Where(query.And(
			query.Equal("runtime_id", batch.runtimeID), query.Equal("status", "pending"),
			query.GreaterThan("expires_at", int64(0)), query.LessThanOrEqual("expires_at", batch.now.UnixMilli()),
		)).OrderBy(query.Ascending("expires_at"), query.Ascending("interaction_id")).Limit(batch.limit).Build()
	if err != nil {
		return nil, fmt.Errorf("build expired Conversation Interaction batch read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read expired Conversation Interaction batch: %w", err)
	}
	candidates := make([]conversationInteractionExpiryCandidate, 0, batch.limit)
	seen := make(map[string]bool, batch.limit)
	for rows.Next() {
		var candidate conversationInteractionExpiryCandidate
		if err = rows.Scan(&candidate.owner, &candidate.conversationID, &candidate.runID, &candidate.interactionID, &candidate.revision, &candidate.expiresAt); err != nil {
			return nil, errors.Join(fmt.Errorf("scan expired Conversation Interaction candidate: %w", err), rows.Close())
		}
		key := candidate.runKey()
		if candidate.owner == "" || candidate.conversationID == "" || candidate.runID == "" || candidate.interactionID == "" || candidate.revision < 1 || candidate.expiresAt < 1 || seen[key] {
			return nil, errors.Join(conversationError("conflict", "interaction_projection_drift"), rows.Close())
		}
		seen[key] = true
		candidates = append(candidates, candidate)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("finish expired Conversation Interaction batch read: %w", err)
	}
	return candidates, nil
}

func (batch *conversationInteractionExpiryCandidateBatch) loadRuns(ctx context.Context, tx *sql.Tx, candidates []conversationInteractionExpiryCandidate) ([]conversationInteractionExpiryRun, error) {
	predicates := make([]query.Predicate, len(candidates))
	for index, candidate := range candidates {
		predicates[index] = query.And(
			agentRunKindPredicate(agentRunKindConversation), query.Equal("owner_key", candidate.owner),
			query.Equal("conversation_id", candidate.conversationID), query.Equal("run_id", candidate.runID), query.Equal("runtime_id", batch.runtimeID),
		)
	}
	statement, args, err := query.NewSelectBuilder(batch.store.store.Renderer(), agentRunTable).
		Columns(conversationRunColumns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build expired Conversation Run batch read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read expired Conversation Run batch: %w", err)
	}
	loaded := make(map[string]conversationRunRow, len(candidates))
	for rows.Next() {
		row, scanErr := scanConversationRun(rows)
		if scanErr != nil {
			return nil, errors.Join(fmt.Errorf("scan expired Conversation Run: %w", scanErr), rows.Close())
		}
		key := conversationOwner(row.Authority) + "\x00" + row.Run.ConversationID + "\x00" + row.Run.ID
		if _, duplicate := loaded[key]; duplicate {
			return nil, errors.Join(conversationError("conflict", "run_projection_drift"), rows.Close())
		}
		loaded[key] = row
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("finish expired Conversation Run batch read: %w", err)
	}

	runs := make([]conversationInteractionExpiryRun, 0, len(candidates))
	for _, candidate := range candidates {
		row, found := loaded[candidate.runKey()]
		if !found {
			continue
		}
		interaction := row.Run.Interaction
		if interaction == nil || interaction.ID != candidate.interactionID || interaction.Revision != candidate.revision || interaction.Status != "pending" ||
			interaction.ExpiresAt.UnixMilli() != candidate.expiresAt || interaction.ExpiresAt.After(batch.now) || !row.Run.Waiting() {
			continue
		}
		runs = append(runs, conversationInteractionExpiryRun{candidate: candidate, row: row})
	}
	return runs, nil
}

func (batch *conversationInteractionExpiryCandidateBatch) loadCommittedStates(ctx context.Context, tx *sql.Tx, runs []conversationInteractionExpiryRun) error {
	identities := make([]harnessRunIdentity, len(runs))
	for index, item := range runs {
		identities[index] = harnessRunIdentity{
			namespace: enterpriseconversation.RunNamespace,
			scopeKey:  enterpriseconversation.RunScopeKey(item.row.Authority, item.candidate.conversationID),
			runID:     harness.RunID(item.candidate.runID),
		}
	}
	states, err := batch.store.harnessCommits.loadCommittedStates(ctx, tx, identities)
	if err != nil {
		return fmt.Errorf("load expired Conversation Interaction Kernel state batch: %w", err)
	}
	for index := range runs {
		identity := identities[index]
		committed, found := states[harnessCommitRunKey(identity.namespace, identity.scopeKey, identity.runID)]
		if !found || committed.State.Status() != harness.RunStateWaiting {
			return conversationError("conflict", "interaction_kernel_state_changed")
		}
		runs[index].committed = committed.CommittedState
	}
	return nil
}

func (batch *conversationInteractionExpiryCandidateBatch) compileCommitRequests(runs []conversationInteractionExpiryRun) ([]harness.CommitRequest, error) {
	requests := make([]harness.CommitRequest, len(runs))
	failure, err := harness.NewEffectFailure(harness.FailureClassTerminal, "interaction_expired")
	if err != nil {
		return nil, fmt.Errorf("compile expired Conversation Interaction failure: %w", err)
	}
	for index, item := range runs {
		committed := item.committed
		decision, decisionErr := batch.kernel.Advance(committed.State, harness.FailSignal{
			Sequence:   committed.State.Sequence() + 1,
			OccurredAt: max(batch.now.UnixMilli(), committed.State.UpdatedAtUnixMilli()),
			Cause:      failure,
		})
		if decisionErr != nil {
			return nil, fmt.Errorf("advance expired Conversation Interaction Kernel state at index %d: %w", index, decisionErr)
		}
		projection := enterpriseconversation.InteractionExpireProjection{
			Scope: enterpriseconversation.InteractionProjectionScope{
				Authority: item.row.Authority, ConversationID: item.candidate.conversationID, RunID: item.candidate.runID,
			},
			InteractionID: item.candidate.interactionID, ExpectedRevision: item.candidate.revision,
			ExpectedExpiresAt: time.UnixMilli(item.candidate.expiresAt).UTC(),
		}
		payload, freezeErr := harness.FreezeInputSnapshot(enterpriseconversation.InteractionExpireProjectionContract, 1, projection)
		if freezeErr != nil {
			return nil, fmt.Errorf("freeze expired Conversation Interaction projection at index %d: %w", index, freezeErr)
		}
		scopeKey := enterpriseconversation.RunScopeKey(item.row.Authority, item.candidate.conversationID)
		requests[index] = harness.CommitRequest{
			RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: scopeKey,
			ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: decision,
			Projections: []harness.ProjectionMutation{{
				HandlerKey:     enterpriseconversation.InteractionProjectionHandlerKey,
				IdempotencyKey: item.candidate.runID + ":interaction:expire:" + item.candidate.interactionID,
				Payload:        payload,
			}},
		}
	}
	return requests, nil
}
