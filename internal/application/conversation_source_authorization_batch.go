package application

import (
	"context"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

type sourceToolAuthorizationEntry struct {
	id            string
	available     bool
	authorization agentsdk.ConversationToolAuthorization
	err           error
}

type sourceToolRecordCandidate struct {
	owner  agentsdk.ConversationRunReference
	record persistence.ConversationToolExecution
	frame  string
}

func sourceToolAuthorizationID(frame string, request agentsdk.ConversationToolRequest, result agentsdk.ConversationToolResult) string {
	return mustConversationDigest([]any{"conversation-source-tool-v1", frame, request, mustConversationDigest(result)})
}

func (audit *conversationSourceAudit) productRecordRequest(owner agentsdk.ConversationRunReference, record persistence.ConversationToolExecution) (agentsdk.ConversationToolRequest, agentsdk.ConversationToolResult, bool) {
	if record.Result == nil || record.Result.Status != "completed" {
		return agentsdk.ConversationToolRequest{}, agentsdk.ConversationToolResult{}, false
	}
	if executionCollaborationTool(record.Call.Name) || record.Call.Name == "delegation_source_read" || record.Call.Name == "plan_update" {
		return agentsdk.ConversationToolRequest{}, agentsdk.ConversationToolResult{}, false
	}
	if _, local := artifactTool(record.Call.Name); local {
		return agentsdk.ConversationToolRequest{}, agentsdk.ConversationToolResult{}, false
	}
	for _, definition := range agentPersonalConversationTools() {
		if definition.Key == record.Call.Name {
			return agentsdk.ConversationToolRequest{}, agentsdk.ConversationToolResult{}, false
		}
	}
	request := agentsdk.ConversationToolRequest{Authority: audit.a, ConversationID: owner.ConversationID, RunID: owner.RunID, Step: record.Step, Call: record.Call, Definition: record.Definition}
	return request, *record.Result, true
}

func (audit *conversationSourceAudit) productRecordPreauthorized(ctx context.Context, owner agentsdk.ConversationRunReference, record persistence.ConversationToolExecution) bool {
	request, result, ok := audit.productRecordRequest(owner, record)
	if !ok {
		return false
	}
	frame, err := audit.sourceCacheKey(ctx, agentsdk.ConversationRunReference{ConversationID: owner.ConversationID, RunID: owner.RunID})
	if err != nil {
		return false
	}
	_, ok = audit.toolRecords[sourceToolAuthorizationID(frame, request, result)]
	return ok
}

func (audit *conversationSourceAudit) preauthorizeProductRecords(ctx context.Context, owner agentsdk.ConversationRunReference, records []persistence.ConversationToolExecution) error {
	candidates := make([]sourceToolRecordCandidate, len(records))
	for index, record := range records {
		candidates[index] = sourceToolRecordCandidate{owner: owner, record: record}
	}
	return audit.preauthorizeProductRecordGroups(ctx, candidates)
}

func (audit *conversationSourceAudit) preauthorizeProductRecordGroups(ctx context.Context, candidates []sourceToolRecordCandidate) error {
	batcher := audit.state.options.SourceAuthorizationBatcher
	if batcher == nil || releasedSourcePurpose(ctx) != "" || len(candidates) == 0 {
		return nil
	}
	ids := make([]string, 0, len(candidates))
	requests := make([]agentsdk.ConversationToolRequest, 0, len(candidates))
	results := make([]agentsdk.ConversationToolResult, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		request, result, ok := audit.productRecordRequest(candidate.owner, candidate.record)
		if !ok {
			continue
		}
		frame := candidate.frame
		if frame == "" {
			var err error
			frame, err = audit.sourceCacheKey(ctx, agentsdk.ConversationRunReference{ConversationID: candidate.owner.ConversationID, RunID: candidate.owner.RunID})
			if err != nil {
				return err
			}
		}
		id := sourceToolAuthorizationID(frame, request, result)
		if _, loaded := audit.toolRecords[id]; loaded || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		requests = append(requests, request)
		results = append(results, result)
	}
	if len(ids) == 0 {
		return nil
	}
	callCtx, cancel := audit.s.externalCallContext(ctx, 20*time.Second)
	defer cancel()
	resultIDs, available, authorizations, itemErrors, err := batcher.AuthorizeConversationSourceRecords(callCtx, ids, requests, results)
	if callCtx.Err() != nil && ctx.Err() == nil {
		return conversationFailure("unavailable", "tool_authorization_timeout")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("authorize stored Conversation Tool result batch: %w", err)
	}
	if len(resultIDs) != len(ids) || len(available) != len(ids) || len(authorizations) != len(ids) || len(itemErrors) != len(ids) {
		return conversationFailure("unavailable", "tool_authorization_unavailable")
	}
	for index, id := range ids {
		if resultIDs[index] != id {
			return conversationFailure("unavailable", "tool_authorization_unavailable")
		}
		audit.toolRecords[id] = sourceToolAuthorizationEntry{id: id, available: available[index], authorization: authorizations[index], err: itemErrors[index]}
	}
	return nil
}

func (audit *conversationSourceAudit) authorizeProductRecord(ctx context.Context, request agentsdk.ConversationToolRequest, result agentsdk.ConversationToolResult) error {
	frame, err := audit.sourceCacheKey(ctx, agentsdk.ConversationRunReference{ConversationID: request.ConversationID, RunID: request.RunID})
	if err != nil {
		return err
	}
	id := sourceToolAuthorizationID(frame, request, result)
	if entry, ok := audit.toolRecords[id]; ok {
		if entry.id != id {
			return conversationFailure("unavailable", "tool_authorization_unavailable")
		}
		if entry.err != nil {
			return entry.err
		}
		if !entry.available {
			return conversationFailure("unavailable", "tool_unavailable")
		}
		if !entry.authorization.Granted {
			return conversationFailure("forbidden", "tool_access_denied")
		}
		return nil
	}
	if err := audit.connectedTool(ctx, request.Call.Name); err != nil {
		return err
	}
	authorization, err := audit.s.authorizeConversationTool(ctx, audit.state.options.ToolHost, request)
	if err != nil {
		return err
	}
	if !authorization.Granted {
		return conversationFailure("forbidden", "tool_access_denied")
	}
	return audit.s.authorizeStoredToolResult(ctx, request, result)
}
