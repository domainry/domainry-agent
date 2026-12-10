package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

const agentTaskToolProjectionChunkSize = 200

var agentTaskToolProjectionColumns = []string{
	"scope_key", "run_id", "call_ref", "call_number", "attempt_number", "tool_key", "input_hash", "output_hash", "status", "error_code",
	"authorization_json", "knowledge_json", "started_at", "finished_at", "duration_milliseconds", "cost_units",
}

func (s *AgentTaskRunStore) hydrateAgentTaskReadModel(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun) error {
	candidateAttempts, err := s.hydrateAgentTaskAttempts(ctx, database, runs)
	if err != nil {
		return err
	}
	if err = s.hydrateAgentTaskMemoryCandidateReceipts(ctx, database, runs, candidateAttempts); err != nil {
		return err
	}
	if err := s.hydrateAgentTaskToolInvocations(ctx, database, runs); err != nil {
		return err
	}
	return s.hydrateAgentTaskOperatorActions(ctx, database, runs)
}

// hydrateAgentTaskProjectionMemory loads only the external memory receipts
// needed to merge a Harness state projection. Tool invocations, operator
// actions and the complete attempt history are read-model concerns; loading
// them for every Kernel commit creates four empty-table reads for simple Tasks.
func (s *AgentTaskRunStore) hydrateAgentTaskProjectionMemory(ctx context.Context, database harnessQueryContext, runs, desired []agentmodel.AgentTaskRun) error {
	if len(runs) != len(desired) {
		return fmt.Errorf("Task Memory projection batch is invalid")
	}
	needsReceipts := false
	for index := range runs {
		currentMemory, desiredMemory := runs[index].Evidence.Memory, desired[index].Evidence.Memory
		if currentMemory != nil && len(currentMemory.Candidates) > 0 || desiredMemory != nil && len(desiredMemory.Candidates) > 0 {
			needsReceipts = true
			break
		}
	}
	if !needsReceipts {
		return nil
	}
	candidateAttempts, err := s.hydrateAgentTaskAttempts(ctx, database, runs)
	if err != nil {
		return err
	}
	return s.hydrateAgentTaskMemoryCandidateReceipts(ctx, database, runs, candidateAttempts)
}

func (s *AgentTaskRunStore) hydrateAgentTaskToolInvocations(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun) error {
	if s == nil || s.store == nil || database == nil || len(runs) == 0 {
		return nil
	}
	indexes := make(map[string]int, len(runs))
	authorizationKeys := make([]map[string]struct{}, len(runs))
	for index := range runs {
		providerAuthorization := runs[index].Evidence.Authorization
		runs[index].Evidence.ToolInvocationRefs = nil
		runs[index].Evidence.ToolInvocations = nil
		runs[index].Evidence.Authorization = nil
		authorizationKeys[index] = make(map[string]struct{}, len(providerAuthorization))
		for _, authorization := range providerAuthorization {
			if err := appendAgentAuthorizationEvidence(&runs[index].Evidence.Authorization, authorizationKeys[index], authorization); err != nil {
				return fmt.Errorf("index Agent Task Provider authorization for run %q: %w", runs[index].ID, err)
			}
		}
		key := taskProjectionKey(runs[index].TenantID, runs[index].ID)
		if _, exists := indexes[key]; exists {
			return fmt.Errorf("duplicate Agent Task Tool projection identity %q", runs[index].ID)
		}
		indexes[key] = index
	}
	seen := make(map[string]bool)
	for offset := 0; offset < len(runs); offset += agentTaskToolProjectionChunkSize {
		end := min(offset+agentTaskToolProjectionChunkSize, len(runs))
		if err := s.hydrateAgentTaskToolChunk(ctx, database, runs, indexes, seen, authorizationKeys, offset, end); err != nil {
			return err
		}
	}
	for index := range runs {
		runs[index].Evidence.ToolInvocationRefs = make([]string, len(runs[index].Evidence.ToolInvocations))
		for itemIndex, item := range runs[index].Evidence.ToolInvocations {
			runs[index].Evidence.ToolInvocationRefs[itemIndex] = item.Ref
		}
	}
	return nil
}

func (s *AgentTaskRunStore) hydrateAgentTaskToolChunk(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun, indexes map[string]int, seen map[string]bool, authorizationKeys []map[string]struct{}, offset, end int) (returnErr error) {
	predicates := make([]query.Predicate, end-offset)
	for index := offset; index < end; index++ {
		predicates[index-offset] = query.And(query.Equal("scope_key", runs[index].TenantID), query.Equal("run_id", runs[index].ID))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentTaskToolCallTable).
		Columns(agentTaskToolProjectionColumns...).Where(query.Or(predicates...)).
		OrderBy(query.Ascending("scope_key"), query.Ascending("run_id"), query.Ascending("call_number")).Build()
	if err != nil {
		return err
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Agent Task Tool projections: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Agent Task Tool projection rows: %w", closeErr))
		}
	}()
	for rows.Next() {
		invocation, scopeKey, runID, _, scanErr := scanAgentTaskToolInvocation(rows)
		if scanErr != nil {
			return scanErr
		}
		position, exists := indexes[taskProjectionKey(scopeKey, runID)]
		identity := taskProjectionKey(scopeKey, runID) + "\x00" + invocation.Ref
		if !exists || seen[identity] {
			return fmt.Errorf("Agent Task Tool projection is invalid for call %q", invocation.Ref)
		}
		seen[identity] = true
		runs[position].Evidence.ToolInvocations = append(runs[position].Evidence.ToolInvocations, invocation)
		if appendErr := appendAgentAuthorizationEvidence(&runs[position].Evidence.Authorization, authorizationKeys[position], invocation.Authorization); appendErr != nil {
			return fmt.Errorf("project Agent Task Tool authorization for call %q: %w", invocation.Ref, appendErr)
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Agent Task Tool projections: %w", err)
	}
	return nil
}

func (s *AgentTaskRunStore) loadAgentTaskToolInvocation(ctx context.Context, database agentTaskToolQueryContext, tenantID, runID, callRef string) (agentmodel.AgentTaskToolInvocationEvidence, bool, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentTaskToolCallTable).Columns(agentTaskToolProjectionColumns...).Where(query.And(
		query.Equal("scope_key", tenantID), query.Equal("run_id", runID), query.Equal("call_ref", callRef),
	)).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentTaskToolInvocationEvidence{}, false, err
	}
	invocation, _, _, _, err := scanAgentTaskToolInvocation(database.QueryRowContext(ctx, statement, args...))
	if err == sql.ErrNoRows {
		return agentmodel.AgentTaskToolInvocationEvidence{}, false, nil
	}
	if err != nil {
		return agentmodel.AgentTaskToolInvocationEvidence{}, false, err
	}
	return invocation, true, nil
}

type agentTaskToolRowScanner interface{ Scan(...any) error }

type agentTaskToolQueryContext interface {
	harnessQueryContext
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanAgentTaskToolInvocation(row agentTaskToolRowScanner) (agentmodel.AgentTaskToolInvocationEvidence, string, string, int64, error) {
	var scopeKey, runID, callRef, toolKey, inputHash, status string
	var callNumber, attemptNumber, startedAt, finishedAt, durationMilliseconds, costUnits int64
	var outputHash, errorCode sql.NullString
	var authorizationJSON, knowledgeJSON []byte
	if err := row.Scan(
		&scopeKey, &runID, &callRef, &callNumber, &attemptNumber, &toolKey, &inputHash, &outputHash, &status, &errorCode,
		&authorizationJSON, &knowledgeJSON, &startedAt, &finishedAt, &durationMilliseconds, &costUnits,
	); err != nil {
		return agentmodel.AgentTaskToolInvocationEvidence{}, "", "", 0, err
	}
	if scopeKey == "" || runID == "" || callRef == "" || callNumber <= 0 || attemptNumber <= 0 || toolKey == "" || inputHash == "" || startedAt <= 0 || costUnits <= 0 {
		return agentmodel.AgentTaskToolInvocationEvidence{}, "", "", 0, fmt.Errorf("Agent Task Tool physical projection is incomplete")
	}
	var authorization agentmodel.AgentAuthorizationEvidence
	if err := unmarshalDurableJSON(authorizationJSON, &authorization); err != nil {
		return agentmodel.AgentTaskToolInvocationEvidence{}, "", "", 0, fmt.Errorf("decode Agent Task Tool authorization: %w", err)
	}
	var knowledge *agentmodel.AgentTaskKnowledgeEvidence
	if len(knowledgeJSON) != 0 {
		var value agentmodel.AgentTaskKnowledgeEvidence
		if err := unmarshalDurableJSON(knowledgeJSON, &value); err != nil {
			return agentmodel.AgentTaskToolInvocationEvidence{}, "", "", 0, fmt.Errorf("decode Agent Task Tool knowledge evidence: %w", err)
		}
		knowledge = value.Clone()
	}
	invocation := agentmodel.AgentTaskToolInvocationEvidence{
		Knowledge: knowledge, Ref: callRef, Attempt: int(attemptNumber), Tool: toolKey, InputHash: inputHash,
		OutputHash: nullStringValue(outputHash), Status: status, ErrorCode: nullStringValue(errorCode), Authorization: authorization,
		StartedAt: timeValueFromMillis(startedAt), DurationMilliseconds: durationMilliseconds, CostUnits: int(costUnits),
	}
	if finishedAt > 0 {
		finished := timeValueFromMillis(finishedAt)
		invocation.FinishedAt = &finished
	}
	return invocation, scopeKey, runID, callNumber, nil
}
