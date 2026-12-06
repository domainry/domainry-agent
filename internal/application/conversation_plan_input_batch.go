package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// conversationPlanInputBatch validates every Evidence and Artifact reference
// before a Plan is persisted. Immutable records are loaded through collection
// ports; per-record work is limited to current authorization and in-memory
// identity checks.
type conversationPlanInputBatch struct {
	service        *ConversationService
	authority      agentsdk.ConversationAuthority
	conversationID string
	runID          string
	step           int
}

func newConversationPlanInputBatch(service *ConversationService, authority agentsdk.ConversationAuthority, conversationID, runID string, step int) *conversationPlanInputBatch {
	return &conversationPlanInputBatch{service: service, authority: authority, conversationID: conversationID, runID: runID, step: step}
}

func (batch *conversationPlanInputBatch) Validate(ctx context.Context, plan agentsdk.ConversationPlan, current map[string]conversationCompiledTool) error {
	if batch == nil || batch.service == nil {
		return conversationFailure("unavailable", "source_read_unavailable")
	}
	evidence, artifacts := planSourceReferences(plan)
	for _, reference := range evidence {
		if reference.ConversationID == batch.conversationID && reference.RunID == batch.runID && reference.Step >= batch.step {
			return conversationFailure("bad_request", "plan_evidence_invalid")
		}
	}
	records, err := newConversationResultRecordBatch(batch.service.repositoryCapabilities().execution.callBatch, batch.authority).Load(ctx, evidence)
	if err != nil {
		return err
	}
	audit := batch.service.sourceAudit(batch.authority, batch.conversationID)
	candidates := make([]sourceToolRecordCandidate, 0, len(records))
	crossIndexes := make([]int, 0, len(records))
	adapterIndexes := make([]int, 0)
	authorizedConversations := make(map[string]bool, len(records))
	for index, record := range records {
		reference := evidence[index]
		if reference.ConversationID == batch.conversationID {
			continue
		}
		if !authorizedConversations[reference.ConversationID] {
			if err = batch.service.authorizeCollaborationConversation(ctx, reference.ConversationID, "execution_read", batch.authority); err != nil {
				return fmt.Errorf("authorize Plan Evidence conversation at index %d: %w", index, err)
			}
			authorizedConversations[reference.ConversationID] = true
		}
		compiled, exists := current[record.Call.Name]
		if !exists {
			return conversationFailure("forbidden", "tool_access_denied")
		}
		if !sameConversationToolDefinition(compiled.definition, record.Definition) {
			return conversationFailure("conflict", "tool_changed")
		}
		if batch.service.toolExecutionAdapters == nil {
			return conversationFailure("unavailable", "tool_adapter_unavailable")
		}
		adapter, resolveErr := batch.service.toolExecutionAdapters.Resolve(record.Call.Name)
		if resolveErr != nil {
			return fmt.Errorf("resolve Plan Evidence Tool adapter at index %d: %w", index, resolveErr)
		}
		if _, ordinaryProduct := adapter.(conversationProductToolExecutionAdapter); !ordinaryProduct {
			adapterIndexes = append(adapterIndexes, index)
			continue
		}
		owner := agentsdk.ConversationRunReference{ConversationID: reference.ConversationID, RunID: reference.RunID}
		candidates = append(candidates, sourceToolRecordCandidate{owner: owner, record: record})
		crossIndexes = append(crossIndexes, index)
	}
	for start := 0; start < len(candidates); start += conversationResultRecordBatchChunk {
		end := min(start+conversationResultRecordBatchChunk, len(candidates))
		if err = audit.preauthorizeProductRecordGroups(ctx, candidates[start:end]); err != nil {
			return fmt.Errorf("authorize Plan Evidence batch starting at index %d: %w", start, err)
		}
	}
	for candidateIndex, candidate := range candidates {
		if _, err = audit.record(ctx, candidate.owner, candidate.record); err != nil {
			return fmt.Errorf("authorize Plan Evidence at index %d: %w", crossIndexes[candidateIndex], err)
		}
	}
	seen := make(map[string]bool, min(len(adapterIndexes), 256))
	for _, index := range adapterIndexes {
		reference, record := evidence[index], records[index]
		if err = batch.service.authorizeConversationRecord(ctx, reference.ConversationID, reference.RunID, record, batch.authority, current, seen, batch.conversationID); err != nil {
			return fmt.Errorf("authorize Plan Evidence adapter at index %d: %w", index, err)
		}
	}
	return newConversationPlanArtifactBatch(batch.service, audit, batch.authority).Authorize(ctx, artifacts)
}
