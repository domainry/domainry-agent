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
	"github.com/domainry/domainry-agent/internal/capability"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

// The call ledger is also the receipt for local effects. Saving it and the
// memory in the same transaction closes the effect/result crash window without
// a second idempotency table. Never take mutation arguments from the caller.
func (s *ConversationStore) ApplyPersonalTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return s.applyLocalTool(ctx, in, agentPersonalToolDefinitions(), func(tx *sql.Tx, claim persistence.ConversationClaim, call persistence.ConversationToolExecution) (agentsdk.ConversationToolResult, error) {
		return s.applyPersonalMemory(ctx, tx, claim, call)
	})
}

func agentPersonalToolDefinitions() []agentsdk.ConversationToolDefinition {
	return capability.ConversationTools()
}

func (s *ConversationStore) applyLocalTool(ctx context.Context, in agentsdk.ConversationToolRequest, definitions []agentsdk.ConversationToolDefinition, apply func(*sql.Tx, persistence.ConversationClaim, persistence.ConversationToolExecution) (agentsdk.ConversationToolResult, error)) (agentsdk.ConversationToolResult, error) {
	return s.applyRunBoundLocalTool(ctx, in, func(agentsdk.ConversationRun) ([]agentsdk.ConversationToolDefinition, error) {
		return definitions, nil
	}, apply)
}

func (s *ConversationStore) applyRunBoundLocalTool(ctx context.Context, in agentsdk.ConversationToolRequest, definitions func(agentsdk.ConversationRun) ([]agentsdk.ConversationToolDefinition, error), apply func(*sql.Tx, persistence.ConversationClaim, persistence.ConversationToolExecution) (agentsdk.ConversationToolResult, error)) (agentsdk.ConversationToolResult, error) {
	var result agentsdk.ConversationToolResult
	if err := conversationAuthority(in.Authority); err != nil {
		return result, err
	}
	claim := persistence.ConversationClaim{Authority: in.Authority, Run: agentsdk.ConversationRun{ID: in.RunID, ConversationID: in.ConversationID}, Owner: in.LeaseOwner, Fence: in.Fence}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		claim.Run = row.Run
		var call persistence.ConversationToolExecution
		found, err := s.readExecutionTool(ctx, tx, claim, in.Step, in.Call.ID, &call)
		if err != nil {
			return err
		}
		callEqual, compareErr := conversationValuesEqual(in.Call, call.Call)
		if compareErr != nil {
			return fmt.Errorf("compare Personal Tool call: %w", compareErr)
		}
		definitionEqual, compareErr := personalToolDefinitionEqual(in.Definition, call.Definition)
		if compareErr != nil {
			return fmt.Errorf("compare Personal Tool definition: %w", compareErr)
		}
		if !found || in.IdempotencyKey == "" || in.IdempotencyKey != call.IdempotencyKey || !callEqual || !definitionEqual {
			return conversationError("conflict", "tool_input_conflict")
		}
		knownDefinitions, err := definitions(row.Run)
		if err != nil {
			return err
		}
		known := false
		for _, definition := range knownDefinitions {
			if definition.Key != call.Call.Name {
				continue
			}
			equal, compareErr := personalToolDefinitionEqual(definition, call.Definition)
			if compareErr != nil {
				return fmt.Errorf("compare registered Personal Tool definition: %w", compareErr)
			}
			if definition.Effect == "write" && equal {
				known = true
			}
		}
		if !known {
			return conversationError("forbidden", "tool_access_denied")
		}
		if !row.Run.WriteScope.Allows(call.Call.Name) {
			record, found, err := s.readInteraction(ctx, tx, claim, in.Step, in.Call.ID, "confirmation")
			if err != nil {
				return err
			}
			i := record.Interaction
			argumentsHash, hashErr := conversationJSONStringHash(call.Call.Arguments)
			if hashErr != nil {
				return fmt.Errorf("hash Personal Tool confirmation arguments: %w", hashErr)
			}
			if !found || i.Status != "approved" || i.RespondedBy != in.Authority.UserID || i.RespondedAt == nil || i.DefinitionHash != conversationToolDefinitionHash(call.Definition) || i.ArgumentsHash != argumentsHash {
				return conversationError("forbidden", "tool_confirmation_required")
			}
		}
		if call.State == "completed" && call.Result != nil {
			result = *call.Result
			return nil
		}
		result, err = apply(tx, claim, call)
		if err != nil {
			var coded *agentsdk.Error
			if !errors.As(err, &coded) || coded.Class != "bad_request" && coded.Class != "conflict" && coded.Class != "not_found" {
				return err
			}
			code := strings.TrimPrefix(coded.Code, "agent.conversation.")
			failure, failureErr := agentharness.NewSanitizedError(agentharness.SanitizedErrorSpec{
				Code: code, Disposition: agentharness.ErrorDispositionFailed,
			})
			if failureErr != nil {
				return fmt.Errorf("sanitize Personal Tool error %q: %w", code, failureErr)
			}
			content, encodeErr := marshalDurableJSON(failure)
			if encodeErr != nil {
				return fmt.Errorf("encode Personal Tool error result: %w", encodeErr)
			}
			result = agentsdk.ConversationToolResult{Status: "failed", ErrorCode: code, Content: content}
		}
		return s.finishExecutionTool(ctx, tx, claim, in.Step, in.Call.ID, result)
	})
	return result, err
}

// Personal tool definitions are contracts, not opaque JSON values. Their
// schema object property order may change while crossing the durable run
// boundary. Use the shared canonical digest that approval and catalog layers
// already use, while keeping call arguments on the strict comparison path.
func personalToolDefinitionEqual(left, right agentsdk.ConversationToolDefinition) (bool, error) {
	leftDigest, err := enterpriseconversation.ToolDefinitionDigest(left)
	if err != nil {
		return false, fmt.Errorf("digest left Personal Tool definition: %w", err)
	}
	rightDigest, err := enterpriseconversation.ToolDefinitionDigest(right)
	if err != nil {
		return false, fmt.Errorf("digest right Personal Tool definition: %w", err)
	}
	return leftDigest == rightDigest, nil
}

func (s *ConversationStore) applyPersonalMemory(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim, call persistence.ConversationToolExecution) (agentsdk.ConversationToolResult, error) {
	var result agentsdk.ConversationToolResult
	var args struct {
		ID               string     `json:"id"`
		Kind             string     `json:"kind"`
		Title            string     `json:"title"`
		Content          string     `json:"content"`
		Enabled          bool       `json:"enabled"`
		Status           string     `json:"status"`
		DoNotMention     bool       `json:"do_not_mention"`
		Scope            string     `json:"scope"`
		AppliesTo        []string   `json:"applies_to"`
		Uncertainty      string     `json:"uncertainty"`
		Importance       float64    `json:"importance"`
		Confidence       float64    `json:"confidence"`
		SupersedesID     string     `json:"supersedes_id"`
		ValidFrom        *time.Time `json:"valid_from"`
		ValidUntil       *time.Time `json:"valid_until"`
		LastVerifiedAt   *time.Time `json:"last_verified_at"`
		CorrectionReason string     `json:"correction_reason"`
		ExpectedRevision int64      `json:"expected_revision"`
	}
	if err := unmarshalDurableJSON([]byte(call.Call.Arguments), &args); err != nil {
		return result, conversationError("bad_request", "memory_invalid")
	}
	if call.Call.Name == "memory_forget" {
		if !personalMemoryKey(args.ID) || args.ExpectedRevision < 1 {
			return result, conversationError("bad_request", "memory_invalid")
		}
		if err := s.deleteMemory(ctx, tx, args.ID, args.ExpectedRevision, claim.Authority); err != nil {
			return result, err
		}
		content, err := marshalDurableJSON(map[string]any{"id": args.ID, "deleted": true})
		if err != nil {
			return result, fmt.Errorf("encode Personal Memory delete result: %w", err)
		}
		return agentsdk.ConversationToolResult{Status: "completed", ResourceID: args.ID, Content: content}, nil
	}
	if args.Kind == "" {
		args.Kind = agentsdk.ConversationMemoryKindUserPreference
	}
	if args.Scope == "" {
		args.Scope = agentsdk.ConversationMemoryScopeTenant
	}
	if args.Status == "" {
		args.Status = agentsdk.AgentMemoryStatusActive
	}
	args.Title = strings.TrimSpace(args.Title)
	args.Content = strings.TrimSpace(args.Content)
	args.Uncertainty = strings.TrimSpace(args.Uncertainty)
	args.CorrectionReason = strings.TrimSpace(args.CorrectionReason)
	args.AppliesTo = normalizeStoredMemoryTopics(args.AppliesTo)
	if call.Call.Name != "memory_save" || !executionText(args.Title, 128, true) || !executionText(args.Content, 512, true) || !executionText(args.Uncertainty, 512, false) || !executionText(args.CorrectionReason, 512, false) || args.ExpectedRevision < 0 || args.ID != "" && (!personalMemoryKey(args.ID) || args.ExpectedRevision == 0) || args.ID == "" && args.ExpectedRevision != 0 || len(args.AppliesTo) > 16 || args.Importance < 0 || args.Importance > 1 || args.Confidence < 0 || args.Confidence > 1 || args.SupersedesID != "" && !personalMemoryKey(args.SupersedesID) || args.SupersedesID != "" && args.SupersedesID == args.ID || args.ValidFrom != nil && args.ValidUntil != nil && !args.ValidUntil.After(*args.ValidFrom) {
		return result, conversationError("bad_request", "memory_invalid")
	}
	if args.Status != agentsdk.AgentMemoryStatusActive && args.Status != agentsdk.AgentMemoryStatusRetracted {
		return result, conversationError("bad_request", "memory_invalid")
	}
	if args.Kind != agentsdk.ConversationMemoryKindUserPreference && args.Kind != agentsdk.ConversationMemoryKindProjectFact && args.Kind != agentsdk.ConversationMemoryKindTaskContext || args.Scope != agentsdk.ConversationMemoryScopeTenant && args.Scope != agentsdk.ConversationMemoryScopeProject && args.Scope != agentsdk.ConversationMemoryScopeConversation && args.Scope != agentsdk.ConversationMemoryScopeTask || args.Kind == agentsdk.ConversationMemoryKindTaskContext && (args.Scope == agentsdk.ConversationMemoryScopeTenant || args.Scope == agentsdk.ConversationMemoryScopeProject) {
		return result, conversationError("bad_request", "memory_scope_invalid")
	}
	for _, topic := range args.AppliesTo {
		if !executionText(topic, 64, true) {
			return result, conversationError("bad_request", "memory_invalid")
		}
	}
	if args.ID == "" {
		args.ID = "mem_" + conversationStringHash(call.IdempotencyKey)[:32]
	}
	scope := agentsdk.ConversationMemoryScope{Kind: args.Scope}
	switch args.Scope {
	case agentsdk.ConversationMemoryScopeProject:
		conversation, err := s.get(ctx, tx, claim.Run.ConversationID, claim.Authority)
		if err != nil || conversation.MemoryPreference.ProjectID == "" {
			return result, conversationError("bad_request", "memory_scope_invalid")
		}
		scope.ProjectID = conversation.MemoryPreference.ProjectID
	case agentsdk.ConversationMemoryScopeConversation:
		scope.ConversationID = claim.Run.ConversationID
	case agentsdk.ConversationMemoryScopeTask:
		if claim.Run.BackgroundTask == nil || claim.Run.BackgroundTask.TaskID == "" {
			return result, conversationError("bad_request", "memory_scope_invalid")
		}
		scope.ConversationID = claim.Run.ConversationID
		scope.TaskID = claim.Run.BackgroundTask.TaskID
	}
	source, err := s.personalMemoryToolSource(ctx, tx, claim)
	if err != nil {
		return result, err
	}
	if args.CorrectionReason != "" {
		source.Kind = "user_correction"
	}
	in := agentsdk.ConversationMemoryWrite{ID: args.ID, Kind: args.Kind, Title: args.Title, Content: args.Content, Enabled: args.Enabled, Status: args.Status, DoNotMention: args.DoNotMention, Scope: scope, AppliesTo: args.AppliesTo, Source: &source, Uncertainty: args.Uncertainty, Importance: args.Importance, Confidence: args.Confidence, SupersedesID: args.SupersedesID, ValidFrom: cloneStoredTime(args.ValidFrom), ValidUntil: cloneStoredTime(args.ValidUntil), LastVerifiedAt: cloneStoredTime(args.LastVerifiedAt), CorrectionReason: args.CorrectionReason, ExpectedRevision: args.ExpectedRevision}
	var memory agentsdk.ConversationMemory
	if err := s.writeMemory(ctx, tx, in, claim.Authority, &memory, true); err != nil {
		return result, err
	}
	content, err := conversationAPIJSON(map[string]any{"memory": memory})
	if err != nil {
		return result, err
	}
	return agentsdk.ConversationToolResult{Status: "completed", ResourceID: memory.ID, Content: content}, nil
}

func (s *ConversationStore) personalMemoryToolSource(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim) (agentsdk.ConversationMemorySource, error) {
	source := agentsdk.ConversationMemorySource{Kind: "user_request", ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, CapturedAt: time.Now().UTC().Truncate(time.Millisecond)}
	if claim.Run.BackgroundTask != nil {
		source.TaskID = claim.Run.BackgroundTask.TaskID
	}
	if claim.Run.UserSeq < 1 {
		return source, nil
	}
	q, queryArgs, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(query.And(conversationItemScope(claim.Authority, claim.Run.ConversationID, conversationItemMessage), query.Equal("seq", claim.Run.UserSeq))).Build()
	if err != nil {
		return source, err
	}
	record, err := scanConversationMessageRecord(tx.QueryRowContext(ctx, q, queryArgs...))
	if err != nil {
		return source, err
	}
	message := record.message
	if message.Role != "user" || message.RunID != claim.Run.ID {
		return source, conversationError("conflict", "memory_source_invalid")
	}
	source.MessageID = message.ID
	return source, nil
}

func personalMemoryKey(value string) bool {
	if len(value) == 0 || len(value) > 96 {
		return false
	}
	for _, c := range value {
		if c != '_' && c != '-' && c != '.' && c != ':' && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

var _ persistence.ConversationPersonalMutationRepository = (*ConversationStore)(nil)
