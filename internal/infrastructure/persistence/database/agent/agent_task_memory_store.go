package agent

import (
	"context"
	"database/sql"
	"reflect"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

// FreezeAgentTaskMemoryContext persists the exact selected item revisions
// before the first model call. The task lease is the write fence; retries read
// the already frozen value and never resolve current memories again.
func (s *AgentTaskRunStore) FreezeAgentTaskMemoryContext(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64, snapshot agentsdk.MemoryContextSnapshot) (resultRun agentmodel.AgentTaskRun, returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	defer rollbackSQLTransaction(tx, "Agent Task Memory freeze", &returnErr)
	read, readArgs, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, run.TenantID).
		Columns(agentTaskProjectionColumns()...).Where(agentTaskLeasePredicate(run.ID, owner, token)).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	current, _, err := scanAgentTaskProjection(tx.QueryRowContext(ctx, read, readArgs...))
	if err == sql.ErrNoRows {
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_fence_rejected")
	} else if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	if current.MemoryContext != nil {
		if current.MemoryContext.ID == snapshot.ID && current.MemoryContext.ContentHash == snapshot.ContentHash {
			return current, tx.Commit()
		}
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_snapshot_conflict")
	}
	previousRevision := current.Revision
	now := time.Now().UTC()
	current.MemoryContext = &snapshot
	current.Evidence.Memory = &agentsdk.AgentMemoryEvidence{
		SnapshotID: snapshot.ID, ContentHash: snapshot.ContentHash, ItemCount: len(snapshot.Items),
		Receipts: append([]agentsdk.MemoryContextReceipt(nil), snapshot.Receipts...), Ranking: snapshot.Ranking,
	}
	current.UpdatedAt, current.Revision = now, current.Revision+1
	raw, err := marshalAgentTaskValueSnapshot(current)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	statementBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, current.TenantID).
		Set("payload_json", raw).Set("updated_at", now.UnixMilli()).
		Where(query.And(agentTaskLeasePredicate(current.ID, owner, token), query.Equal("task_revision", previousRevision)))
	statement, args, err := setAgentTaskRuntimeProjection(statementBuilder, current).Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	if !updated {
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_fence_rejected")
	}
	return current, tx.Commit()
}

func (s *AgentTaskRunStore) SaveAgentTaskMemoryCandidateReceipts(ctx context.Context, run agentmodel.AgentTaskRun, receipts []agentsdk.AgentMemoryCandidateReceipt) (resultRun agentmodel.AgentTaskRun, returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	defer rollbackSQLTransaction(tx, "Agent Task Memory candidate receipt", &returnErr)
	read, readArgs, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, run.TenantID).
		Columns(agentTaskProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", run.ID))).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	current, _, err := scanAgentTaskProjection(tx.QueryRowContext(ctx, read, readArgs...))
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	runs := []agentmodel.AgentTaskRun{current}
	candidateAttempts, err := s.hydrateAgentTaskAttempts(ctx, tx, runs)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	if err = s.hydrateAgentTaskMemoryCandidateReceipts(ctx, tx, runs, candidateAttempts); err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	current = runs[0]
	if !current.Status.Terminal() || current.Evidence.Memory == nil || len(current.Evidence.Memory.Candidates) == 0 {
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_candidate_state_invalid")
	}
	if reflect.DeepEqual(current.Evidence.Memory.CandidateReceipts, receipts) {
		return current, tx.Commit()
	}
	if len(current.Evidence.Memory.CandidateReceipts) != 0 && !memoryCandidateReceiptsRetryable(current.Evidence.Memory.CandidateReceipts) || current.Revision != run.Revision {
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_candidate_receipt_conflict")
	}
	hadReceipts := len(current.Evidence.Memory.CandidateReceipts) != 0
	if len(receipts) != len(current.Evidence.Memory.Candidates) {
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_candidate_receipt_conflict")
	}
	receiptByCandidate := make(map[string]agentsdk.AgentMemoryCandidateReceipt, len(receipts))
	for _, receipt := range receipts {
		if !validAgentTaskMemoryCandidateReceipt(receipt) || receiptByCandidate[receipt.CandidateID].CandidateID != "" {
			return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_candidate_receipt_conflict")
		}
		receiptByCandidate[receipt.CandidateID] = receipt
	}
	ordered := make([]agentsdk.AgentMemoryCandidateReceipt, len(current.Evidence.Memory.Candidates))
	for index, candidate := range current.Evidence.Memory.Candidates {
		receipt, found := receiptByCandidate[candidate.ID]
		if !found {
			return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_candidate_receipt_conflict")
		}
		ordered[index] = receipt
	}
	previousRevision := current.Revision
	current.Evidence.Memory.CandidateReceipts = ordered
	current.UpdatedAt, current.Revision = time.Now().UTC(), current.Revision+1
	attemptNumber := candidateAttempts[taskProjectionKey(current.TenantID, current.ID)]
	if attemptNumber <= 0 {
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_candidate_state_invalid")
	}
	if hadReceipts {
		err = s.updateAgentTaskMemoryCandidateReceiptBatch(ctx, tx, current, attemptNumber)
	} else {
		err = s.insertAgentTaskMemoryCandidateReceiptCollection(ctx, tx, current, attemptNumber)
	}
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	raw, err := marshalAgentTaskValueSnapshot(current)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	statementBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, current.TenantID).
		Set("memory_candidate_state", memoryCandidateState(current.Evidence.Memory)).Set("payload_json", raw).Set("updated_at", current.UpdatedAt.UnixMilli()).
		Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", current.ID), query.Equal("status", string(current.Status)), query.Equal("task_revision", previousRevision)))
	statement, args, err := setAgentTaskRuntimeProjection(statementBuilder, current).Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	if !updated {
		return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.memory_candidate_receipt_conflict")
	}
	return current, tx.Commit()
}

func memoryCandidateReceiptsRetryable(receipts []agentsdk.AgentMemoryCandidateReceipt) bool {
	for _, receipt := range receipts {
		if receipt.Disposition == agentsdk.AgentMemoryCandidateFailed {
			return true
		}
	}
	return false
}
