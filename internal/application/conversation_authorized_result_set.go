package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationAuthorizedResultEntry struct {
	reference agentsdk.ConversationResultReference
	result    agentsdk.ConversationToolResult
}

// conversationAuthorizedResultSet is a request-scoped identity map for
// immutable Tool results. Missing references are resolved through the exact
// execution-call collection port, authorized as one collection, and cached so
// repeated compaction passes never repeat storage or policy I/O.
type conversationAuthorizedResultSet struct {
	service   conversationAuthorizedResultDependencies
	records   dataaccess.ConversationExecutionCallBatchReader
	adapters  *conversationToolExecutionAdapterRegistry
	authority agentsdk.ConversationAuthority
	recipient string
	current   map[string]conversationCompiledTool
	entries   map[string]conversationAuthorizedResultEntry
	audit     *conversationSourceAudit
}

type conversationAuthorizedResultDependencies interface {
	authorizeCollaborationConversation(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationRecord(context.Context, string, string, persistence.ConversationToolExecution, agentsdk.ConversationAuthority, map[string]conversationCompiledTool, map[string]bool, string) error
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
}

func newConversationAuthorizedResultSet(service conversationAuthorizedResultDependencies, records dataaccess.ConversationExecutionCallBatchReader, adapters *conversationToolExecutionAdapterRegistry, authority agentsdk.ConversationAuthority, recipient string, current map[string]conversationCompiledTool) *conversationAuthorizedResultSet {
	var audit *conversationSourceAudit
	if service != nil {
		audit = service.sourceAudit(authority, recipient)
	}
	return newConversationAuthorizedResultSetWithAudit(service, records, adapters, authority, recipient, current, audit)
}

func newConversationAuthorizedResultSetWithAudit(service conversationAuthorizedResultDependencies, records dataaccess.ConversationExecutionCallBatchReader, adapters *conversationToolExecutionAdapterRegistry, authority agentsdk.ConversationAuthority, recipient string, current map[string]conversationCompiledTool, audit *conversationSourceAudit) *conversationAuthorizedResultSet {
	return &conversationAuthorizedResultSet{
		service: service, records: records, adapters: adapters, authority: authority, recipient: recipient, current: current,
		entries: make(map[string]conversationAuthorizedResultEntry), audit: audit,
	}
}

func conversationResultReferenceKey(reference agentsdk.ConversationResultReference) string {
	return mustConversationDigest(reference)
}

func (set *conversationAuthorizedResultSet) Load(ctx context.Context, references []agentsdk.ConversationResultReference) error {
	if len(references) == 0 {
		return nil
	}
	if set == nil || set.service == nil {
		return conversationFailure("unavailable", "result_read_unavailable")
	}
	missing := make([]agentsdk.ConversationResultReference, 0, len(references))
	pending := make(map[string]agentsdk.ConversationResultReference, len(references))
	for _, reference := range references {
		key := conversationResultReferenceKey(reference)
		if entry, loaded := set.entries[key]; loaded {
			if entry.reference != reference {
				return conversationFailure("conflict", "result_reference_changed")
			}
			continue
		}
		if previous, loaded := pending[key]; loaded {
			if previous != reference {
				return conversationFailure("conflict", "result_reference_changed")
			}
			continue
		}
		pending[key] = reference
		missing = append(missing, reference)
	}
	if len(missing) == 0 {
		return nil
	}
	records, err := newConversationResultRecordBatch(set.records, set.authority).Load(ctx, missing)
	if err != nil {
		return fmt.Errorf("load authorized Conversation results: %w", err)
	}
	if err = set.authorize(ctx, missing, records); err != nil {
		return err
	}
	for index, record := range records {
		set.entries[conversationResultReferenceKey(missing[index])] = conversationAuthorizedResultEntry{reference: missing[index], result: *record.Result}
	}
	return nil
}

func (set *conversationAuthorizedResultSet) Result(reference agentsdk.ConversationResultReference) (agentsdk.ConversationToolResult, error) {
	if set == nil {
		return agentsdk.ConversationToolResult{}, conversationFailure("unavailable", "result_read_unavailable")
	}
	entry, loaded := set.entries[conversationResultReferenceKey(reference)]
	if !loaded || entry.reference != reference {
		return agentsdk.ConversationToolResult{}, conversationFailure("conflict", "result_reference_invalid")
	}
	return entry.result, nil
}

func (set *conversationAuthorizedResultSet) authorize(ctx context.Context, references []agentsdk.ConversationResultReference, records []persistence.ConversationToolExecution) error {
	if len(references) != len(records) {
		return conversationFailure("unavailable", "result_read_unavailable")
	}
	audit := set.audit
	if audit == nil {
		return conversationFailure("unavailable", "source_read_unavailable")
	}
	candidates := make([]sourceToolRecordCandidate, 0, len(records))
	candidateIndexes := make([]int, 0, len(records))
	adapterIndexes := make([]int, 0)
	authorizedConversations := make(map[string]bool, len(records))
	for index, record := range records {
		reference := references[index]
		if reference.ConversationID == set.recipient {
			continue
		}
		if !authorizedConversations[reference.ConversationID] {
			if err := set.service.authorizeCollaborationConversation(ctx, reference.ConversationID, "execution_read", set.authority); err != nil {
				return fmt.Errorf("authorize Conversation result owner at index %d: %w", index, err)
			}
			authorizedConversations[reference.ConversationID] = true
		}
		compiled, exists := set.current[record.Call.Name]
		if !exists {
			return conversationFailure("forbidden", "tool_access_denied")
		}
		if !sameConversationToolDefinition(compiled.definition, record.Definition) {
			return conversationFailure("conflict", "tool_changed")
		}
		if set.adapters == nil {
			return conversationFailure("unavailable", "tool_adapter_unavailable")
		}
		adapter, err := set.adapters.Resolve(record.Call.Name)
		if err != nil {
			return fmt.Errorf("resolve Conversation result Tool adapter at index %d: %w", index, err)
		}
		if _, ordinaryProduct := adapter.(conversationProductToolExecutionAdapter); !ordinaryProduct {
			adapterIndexes = append(adapterIndexes, index)
			continue
		}
		candidates = append(candidates, sourceToolRecordCandidate{
			owner:  agentsdk.ConversationRunReference{ConversationID: reference.ConversationID, RunID: reference.RunID},
			record: record,
		})
		candidateIndexes = append(candidateIndexes, index)
	}
	for start := 0; start < len(candidates); start += conversationResultRecordBatchChunk {
		end := min(start+conversationResultRecordBatchChunk, len(candidates))
		if err := audit.preauthorizeProductRecordGroups(ctx, candidates[start:end]); err != nil {
			return fmt.Errorf("authorize Conversation result batch starting at index %d: %w", candidateIndexes[start], err)
		}
	}
	for index, candidate := range candidates {
		if _, err := audit.record(ctx, candidate.owner, candidate.record); err != nil {
			return fmt.Errorf("authorize Conversation result at index %d: %w", candidateIndexes[index], err)
		}
	}
	seen := make(map[string]bool, min(len(adapterIndexes), 256))
	for _, index := range adapterIndexes {
		reference, record := references[index], records[index]
		if err := set.service.authorizeConversationRecord(ctx, reference.ConversationID, reference.RunID, record, set.authority, set.current, seen, set.recipient); err != nil {
			return fmt.Errorf("authorize Conversation result adapter at index %d: %w", index, err)
		}
	}
	return nil
}
