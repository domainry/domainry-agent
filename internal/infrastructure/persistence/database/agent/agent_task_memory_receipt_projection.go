package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

const agentTaskMemoryReceiptProjectionChunkSize = 200

// hydrateAgentTaskMemoryCandidateReceipts joins the latest Provider-owned
// candidate collection with the Agent-owned settlement ledger. It performs
// one set query per bounded Run chunk and never reads receipts Run by Run.
func (s *AgentTaskRunStore) hydrateAgentTaskMemoryCandidateReceipts(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun, candidateAttempts map[string]int64) error {
	if s == nil || s.store == nil || database == nil || len(runs) == 0 {
		return nil
	}
	indexes := make(map[string]int, len(runs))
	candidateOrdinals := make([]map[string]int64, len(runs))
	for index := range runs {
		key := taskProjectionKey(runs[index].TenantID, runs[index].ID)
		if _, duplicate := indexes[key]; duplicate {
			return fmt.Errorf("duplicate Agent Task Memory receipt projection identity %q", runs[index].ID)
		}
		indexes[key] = index
		if runs[index].Evidence.Memory == nil {
			continue
		}
		runs[index].Evidence.Memory.CandidateReceipts = nil
		candidateOrdinals[index] = make(map[string]int64, len(runs[index].Evidence.Memory.Candidates))
		for candidateIndex, candidate := range runs[index].Evidence.Memory.Candidates {
			candidateID := strings.TrimSpace(candidate.ID)
			if candidateID == "" || len(candidateID) > 255 || candidateID != candidate.ID || candidateOrdinals[index][candidateID] != 0 {
				return fmt.Errorf("Agent Task Memory candidate projection is invalid for run %q", runs[index].ID)
			}
			candidateOrdinals[index][candidateID] = int64(candidateIndex + 1)
		}
	}
	counts := make([]int, len(runs))
	seen := make(map[string]bool)
	for offset := 0; offset < len(runs); offset += agentTaskMemoryReceiptProjectionChunkSize {
		end := min(offset+agentTaskMemoryReceiptProjectionChunkSize, len(runs))
		if err := s.hydrateAgentTaskMemoryReceiptChunk(ctx, database, runs, indexes, candidateOrdinals, candidateAttempts, counts, seen, offset, end); err != nil {
			return err
		}
	}
	for index := range runs {
		if counts[index] != 0 && counts[index] != len(candidateOrdinals[index]) {
			return fmt.Errorf("Agent Task Memory receipt collection is incomplete for run %q", runs[index].ID)
		}
	}
	return nil
}

func (s *AgentTaskRunStore) hydrateAgentTaskMemoryReceiptChunk(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun, indexes map[string]int, candidateOrdinals []map[string]int64, candidateAttempts map[string]int64, counts []int, seen map[string]bool, offset, end int) (returnErr error) {
	predicates := make([]query.Predicate, end-offset)
	for index := offset; index < end; index++ {
		key := taskProjectionKey(runs[index].TenantID, runs[index].ID)
		attempt := candidateAttempts[key]
		if attempt <= 0 {
			attempt = -1
		}
		predicates[index-offset] = query.And(
			query.Equal("scope_key", runs[index].TenantID), query.Equal("run_id", runs[index].ID), query.Equal("attempt_number", attempt),
		)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentTaskMemoryReceiptTable).Columns(
		"scope_key", "run_id", "attempt_number", "candidate_ordinal", "candidate_id", "disposition", "memory_id", "memory_revision", "reason_code", "settled_at",
	).Where(query.Or(predicates...)).OrderBy(
		query.Ascending("scope_key"), query.Ascending("run_id"), query.Ascending("attempt_number"), query.Ascending("candidate_ordinal"),
	).Build()
	if err != nil {
		return err
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Agent Task Memory receipt projections: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Agent Task Memory receipt projection rows: %w", closeErr))
		}
	}()
	for rows.Next() {
		var scopeKey, runID, candidateID, disposition string
		var attemptNumber, candidateOrdinal, settledAt int64
		var memoryID, memoryRevision, reason sql.NullString
		if err = rows.Scan(
			&scopeKey, &runID, &attemptNumber, &candidateOrdinal, &candidateID, &disposition, &memoryID, &memoryRevision, &reason, &settledAt,
		); err != nil {
			return fmt.Errorf("scan Agent Task Memory receipt projection: %w", err)
		}
		key := taskProjectionKey(scopeKey, runID)
		position, exists := indexes[key]
		identity := key + "\x00" + fmt.Sprint(attemptNumber) + "\x00" + candidateID
		receipt := agentsdk.AgentMemoryCandidateReceipt{
			CandidateID: candidateID, Disposition: disposition, MemoryID: nullStringValue(memoryID), Revision: nullStringValue(memoryRevision), Reason: nullStringValue(reason),
		}
		if !exists || attemptNumber != candidateAttempts[key] || candidateOrdinal <= 0 || candidateOrdinals[position][candidateID] != candidateOrdinal || settledAt <= 0 || seen[identity] || !validAgentTaskMemoryCandidateReceipt(receipt) {
			return fmt.Errorf("Agent Task Memory receipt projection is invalid for run %q candidate %q", runID, candidateID)
		}
		seen[identity] = true
		counts[position]++
		if runs[position].Evidence.Memory == nil {
			return fmt.Errorf("Agent Task Memory candidate projection is unavailable for run %q", runID)
		}
		runs[position].Evidence.Memory.CandidateReceipts = append(runs[position].Evidence.Memory.CandidateReceipts, receipt)
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Agent Task Memory receipt projections: %w", err)
	}
	return nil
}

func validAgentTaskMemoryCandidateReceipt(receipt agentsdk.AgentMemoryCandidateReceipt) bool {
	if strings.TrimSpace(receipt.CandidateID) != receipt.CandidateID || receipt.CandidateID == "" || len(receipt.CandidateID) > 255 ||
		len(receipt.MemoryID) > 255 || len(receipt.Revision) > 128 || len(receipt.Reason) > 512 {
		return false
	}
	switch receipt.Disposition {
	case agentsdk.AgentMemoryCandidateDuplicate, agentsdk.AgentMemoryCandidateAutoApproved, agentsdk.AgentMemoryCandidateReviewRequired:
		return strings.TrimSpace(receipt.MemoryID) != "" && strings.TrimSpace(receipt.Revision) != ""
	case agentsdk.AgentMemoryCandidateNotSubmitted, agentsdk.AgentMemoryCandidateFailed:
		return receipt.MemoryID == "" && receipt.Revision == "" && strings.TrimSpace(receipt.Reason) != ""
	default:
		return false
	}
}

func (s *AgentTaskRunStore) persistAgentTaskMemoryCandidateReceiptsBatch(ctx context.Context, tx *sql.Tx, currents map[string]agentmodel.AgentTaskRun, projected []agentmodel.AgentTaskRun) error {
	if len(projected) == 0 {
		return nil
	}
	builder := query.NewInsertBuilder(s.store.Renderer(), agentTaskMemoryReceiptTable).Columns(
		"scope_key", "run_id", "attempt_number", "candidate_ordinal", "candidate_id", "disposition", "memory_id", "memory_revision", "reason_code", "settled_at",
	)
	rowCount := 0
	for _, run := range projected {
		current, exists := currents[taskProjectionKey(run.TenantID, run.ID)]
		if !exists {
			return fmt.Errorf("Agent Task Memory receipt current projection is missing for run %q", run.ID)
		}
		memory := run.Evidence.Memory
		if memory == nil || len(memory.Candidates) == 0 {
			if memory != nil && len(memory.CandidateReceipts) != 0 {
				return fmt.Errorf("Agent Task Memory receipts have no candidates for run %q", run.ID)
			}
			continue
		}
		if current.Evidence.Memory == nil || !reflect.DeepEqual(current.Evidence.Memory.Candidates, memory.Candidates) {
			return fmt.Errorf("Agent Task Memory candidates do not match the settled Provider Effect for run %q", run.ID)
		}
		if len(memory.CandidateReceipts) == 0 {
			continue
		}
		if reflect.DeepEqual(current.Evidence.Memory.CandidateReceipts, memory.CandidateReceipts) {
			continue
		}
		if len(current.Evidence.Memory.CandidateReceipts) != 0 || run.Attempt <= 0 || len(memory.CandidateReceipts) != len(memory.Candidates) {
			return fmt.Errorf("Agent Task Memory receipt collection conflicts for run %q", run.ID)
		}
		receipts := make(map[string]agentsdk.AgentMemoryCandidateReceipt, len(memory.CandidateReceipts))
		for _, receipt := range memory.CandidateReceipts {
			if !validAgentTaskMemoryCandidateReceipt(receipt) || receipts[receipt.CandidateID].CandidateID != "" {
				return fmt.Errorf("Agent Task Memory receipt collection is invalid for run %q", run.ID)
			}
			receipts[receipt.CandidateID] = receipt
		}
		for candidateIndex, candidate := range memory.Candidates {
			receipt, found := receipts[candidate.ID]
			if !found {
				return fmt.Errorf("Agent Task Memory receipt is missing for run %q candidate %q", run.ID, candidate.ID)
			}
			builder = builder.Values(
				run.TenantID, run.ID, run.Attempt, candidateIndex+1, candidate.ID, receipt.Disposition,
				nullableHarnessText(receipt.MemoryID), nullableHarnessText(receipt.Revision), nullableHarnessText(receipt.Reason), run.UpdatedAt.UnixMilli(),
			)
			rowCount++
		}
	}
	if rowCount == 0 {
		return nil
	}
	statement, args, err := builder.Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("insert Agent Task Memory receipt batch: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count inserted Agent Task Memory receipt batch: %w", err)
	}
	if rows != int64(rowCount) {
		return fmt.Errorf("insert Agent Task Memory receipt batch: expected %d rows, wrote %d", rowCount, rows)
	}
	return nil
}

func (s *AgentTaskRunStore) updateAgentTaskMemoryCandidateReceiptBatch(ctx context.Context, tx *sql.Tx, run agentmodel.AgentTaskRun, attemptNumber int64) error {
	if run.Evidence.Memory == nil || len(run.Evidence.Memory.Candidates) == 0 || len(run.Evidence.Memory.CandidateReceipts) != len(run.Evidence.Memory.Candidates) || attemptNumber <= 0 {
		return fmt.Errorf("Agent Task Memory receipt update is invalid for run %q", run.ID)
	}
	receipts := make(map[string]agentsdk.AgentMemoryCandidateReceipt, len(run.Evidence.Memory.CandidateReceipts))
	for _, receipt := range run.Evidence.Memory.CandidateReceipts {
		if !validAgentTaskMemoryCandidateReceipt(receipt) || receipts[receipt.CandidateID].CandidateID != "" {
			return fmt.Errorf("Agent Task Memory receipt update is invalid for run %q", run.ID)
		}
		receipts[receipt.CandidateID] = receipt
	}
	matches := make([]query.Predicate, len(run.Evidence.Memory.Candidates))
	dispositions := make([]any, len(matches))
	memoryIDs := make([]any, len(matches))
	memoryRevisions := make([]any, len(matches))
	reasons := make([]any, len(matches))
	for index, candidate := range run.Evidence.Memory.Candidates {
		receipt, found := receipts[candidate.ID]
		if !found {
			return fmt.Errorf("Agent Task Memory receipt update is missing candidate %q for run %q", candidate.ID, run.ID)
		}
		matches[index] = query.And(
			query.Equal("scope_key", run.TenantID), query.Equal("run_id", run.ID), query.Equal("attempt_number", attemptNumber), query.Equal("candidate_id", candidate.ID),
		)
		dispositions[index] = receipt.Disposition
		memoryIDs[index] = nullableHarnessText(receipt.MemoryID)
		memoryRevisions[index] = nullableHarnessText(receipt.Revision)
		reasons[index] = nullableHarnessText(receipt.Reason)
	}
	builder := query.NewUpdateBuilder(s.store.Renderer(), agentTaskMemoryReceiptTable).
		SetExpression("disposition", taskProjectionCase(matches, func(index int) any { return dispositions[index] }, "disposition")).
		SetExpression("memory_id", taskProjectionCase(matches, func(index int) any { return memoryIDs[index] }, "memory_id")).
		SetExpression("memory_revision", taskProjectionCase(matches, func(index int) any { return memoryRevisions[index] }, "memory_revision")).
		SetExpression("reason_code", taskProjectionCase(matches, func(index int) any { return reasons[index] }, "reason_code")).
		Set("settled_at", run.UpdatedAt.UnixMilli()).Where(query.Or(matches...))
	statement, args, err := builder.Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("update Agent Task Memory receipt batch: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count updated Agent Task Memory receipt batch: %w", err)
	}
	if rows != int64(len(matches)) {
		return fmt.Errorf("update Agent Task Memory receipt batch: expected %d rows, updated %d", len(matches), rows)
	}
	return nil
}

func (s *AgentTaskRunStore) insertAgentTaskMemoryCandidateReceiptCollection(ctx context.Context, tx *sql.Tx, run agentmodel.AgentTaskRun, attemptNumber int64) error {
	if run.Evidence.Memory == nil || len(run.Evidence.Memory.Candidates) == 0 || len(run.Evidence.Memory.CandidateReceipts) != len(run.Evidence.Memory.Candidates) || attemptNumber <= 0 {
		return fmt.Errorf("Agent Task Memory receipt insert is invalid for run %q", run.ID)
	}
	receipts := make(map[string]agentsdk.AgentMemoryCandidateReceipt, len(run.Evidence.Memory.CandidateReceipts))
	for _, receipt := range run.Evidence.Memory.CandidateReceipts {
		if !validAgentTaskMemoryCandidateReceipt(receipt) || receipts[receipt.CandidateID].CandidateID != "" {
			return fmt.Errorf("Agent Task Memory receipt insert is invalid for run %q", run.ID)
		}
		receipts[receipt.CandidateID] = receipt
	}
	builder := query.NewInsertBuilder(s.store.Renderer(), agentTaskMemoryReceiptTable).Columns(
		"scope_key", "run_id", "attempt_number", "candidate_ordinal", "candidate_id", "disposition", "memory_id", "memory_revision", "reason_code", "settled_at",
	)
	for index, candidate := range run.Evidence.Memory.Candidates {
		receipt, found := receipts[candidate.ID]
		if !found {
			return fmt.Errorf("Agent Task Memory receipt insert is missing candidate %q for run %q", candidate.ID, run.ID)
		}
		builder = builder.Values(
			run.TenantID, run.ID, attemptNumber, index+1, candidate.ID, receipt.Disposition,
			nullableHarnessText(receipt.MemoryID), nullableHarnessText(receipt.Revision), nullableHarnessText(receipt.Reason), run.UpdatedAt.UnixMilli(),
		)
	}
	statement, args, err := builder.Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("insert Agent Task Memory receipt collection: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count inserted Agent Task Memory receipt collection: %w", err)
	}
	if rows != int64(len(run.Evidence.Memory.Candidates)) {
		return fmt.Errorf("insert Agent Task Memory receipt collection: expected %d rows, wrote %d", len(run.Evidence.Memory.Candidates), rows)
	}
	return nil
}
