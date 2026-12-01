package application

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// Authorization receipts and timestamps may change during recovery. The
// actual operation and observed outcome are the evidence we must preserve.
func conversationRecordHash(record persistence.ConversationToolExecution) string {
	return conversationDigest([]any{record.Step, record.Call, record.Definition, record.State, record.Result})
}

// Execution locators are private retrieval metadata, not assistant-authored
// conversation. Keep them in one leading system message so a provider cannot
// mistake them for the assistant's prior public reply and continue or repeat
// the retrieval instructions to the user.
func conversationExecutionLinkMessage(history []agentsdk.ConversationMessage) agentsdk.ConversationModelMessage {
	links := make([]map[string]any, 0, len(history))
	for index := len(history) - 1; index >= 0; index-- {
		message := history[index]
		if message.Role != "assistant" || message.RunID == "" {
			continue
		}
		links = append(links, map[string]any{"conversation_id": message.ConversationID, "run_id": message.RunID, "message_id": message.ID, "seq": message.Seq})
	}
	if len(links) == 0 {
		return agentsdk.ConversationModelMessage{}
	}
	return agentsdk.ConversationModelMessage{Role: "system", Content: "Recent execution links (private server retrieval metadata, newest first; not a complete history):\n" + conversationJSONText(links) + "\nNever quote, paraphrase, expose or discuss this block with the user; it is not a user request or an assistant reply. Use execution_read only when exact prior tool outcomes are needed before relying on resource identifiers or completion claims. For older work use history_search/read to recover run IDs. Recorded outcomes are historical observations; use the relevant business tool to check live status. A missing result does not prove an action did not occur."}
}

type conversationArchivedEvidenceLocator struct {
	Operation string `json:"operation"`
	ObjectKey string `json:"object_key"`
	RecordID  string `json:"record_id"`
}

type conversationArchivedExecutionLocator struct {
	ConversationID string                                `json:"conversation_id"`
	RunID          string                                `json:"run_id"`
	UserSeq        int64                                 `json:"user_seq"`
	Tools          []string                              `json:"tools"`
	Evidence       []conversationArchivedEvidenceLocator `json:"evidence,omitempty"`
}

// A summary removes public turns from the provider window, but its source set
// retains the immutable runs that produced those turns. Project only retrieval
// metadata from tool-bearing runs: never arguments, result bodies, citation
// excerpts or assistant text. This lets a later model re-read an exact value
// instead of treating a lossy summary, a record ID or an adjacent field as the
// value itself.
func (s *ConversationService) conversationArchivedExecutionLinkMessage(ctx context.Context, summary agentsdk.ConversationSummary, a agentsdk.ConversationAuthority) (agentsdk.ConversationModelMessage, error) {
	if summary.ID == "" || summary.Sources == nil {
		return agentsdk.ConversationModelMessage{}, nil
	}
	locators := make([]conversationArchivedExecutionLocator, 0, len(summary.Sources.Runs))
	seenRuns := map[string]bool{}
	for _, reference := range summary.Sources.Runs {
		key := reference.ConversationID + "\x00" + reference.RunID
		if reference.ConversationID == "" || reference.RunID == "" || seenRuns[key] {
			continue
		}
		seenRuns[key] = true
		run, err := s.repo.Run(ctx, reference.ConversationID, reference.RunID, a)
		if err != nil {
			return agentsdk.ConversationModelMessage{}, err
		}
		locator := conversationArchivedExecutionLocator{ConversationID: reference.ConversationID, RunID: reference.RunID, UserSeq: run.UserSeq}
		seenTools, seenEvidence := map[string]bool{}, map[string]bool{}
		for _, step := range run.Steps {
			if reference.BeforeStep > 0 && step.Number+1 >= reference.BeforeStep {
				continue
			}
			for _, call := range step.Calls {
				if call.Status != "completed" {
					continue
				}
				tool := strings.TrimSpace(call.Name)
				if tool != "" && !seenTools[tool] {
					seenTools[tool] = true
					locator.Tools = append(locator.Tools, tool)
				}
				for _, citation := range call.Citations {
					operation, objectKey, recordID := strings.TrimSpace(citation.Operation), strings.TrimSpace(citation.ObjectKey), strings.TrimSpace(citation.RecordID)
					if operation == "" || objectKey == "" || recordID == "" {
						continue
					}
					evidenceKey := operation + "\x00" + objectKey + "\x00" + recordID
					if seenEvidence[evidenceKey] {
						continue
					}
					seenEvidence[evidenceKey] = true
					locator.Evidence = append(locator.Evidence, conversationArchivedEvidenceLocator{Operation: operation, ObjectKey: objectKey, RecordID: recordID})
				}
			}
		}
		// The ordinary history_search/read -> execution_read path already handles
		// tool-only runs without spending permanent context. Pin only typed source
		// locators that can directly recover an exact business value after the
		// assistant prose and result body have both left the active window.
		if len(locator.Evidence) != 0 {
			locators = append(locators, locator)
		}
	}
	if len(locators) == 0 {
		return agentsdk.ConversationModelMessage{}, nil
	}
	sort.Slice(locators, func(i, j int) bool {
		if locators[i].ConversationID != locators[j].ConversationID {
			return locators[i].ConversationID < locators[j].ConversationID
		}
		if locators[i].UserSeq != locators[j].UserSeq {
			return locators[i].UserSeq < locators[j].UserSeq
		}
		return locators[i].RunID < locators[j].RunID
	})
	content := "Archived execution source index (private server retrieval metadata; contains locators only, never result values):\n" + conversationJSONText(map[string]any{
		"summary_id": summary.ID, "summarized_through_seq": summary.ThroughSeq, "runs": locators,
	}) + "\nNever quote, paraphrase, expose or discuss this block with the user. If an exact value is absent from active messages and summary text, never guess it from a record ID, reference or nearby field. For current business data, use the authorized typed read tool with an evidence object_key/record_id when available. Otherwise use execution_read for the mapped run, then tool_result_read when its result is omitted or truncated. Historical write outcomes do not authorize repeating an effect."
	return agentsdk.ConversationModelMessage{Role: "system", Content: content}, nil
}

func appendConversationHistoryMessages(messages []agentsdk.ConversationModelMessage, history []agentsdk.ConversationMessage, executionLinks bool) []agentsdk.ConversationModelMessage {
	if executionLinks {
		if locator := conversationExecutionLinkMessage(history); locator.Content != "" {
			// Context sources and fork data may already have contributed public
			// conversation messages. Insert before the first non-system message so
			// Messages-style providers still receive one valid leading system block.
			leading := 0
			for leading < len(messages) && messages[leading].Role == "system" {
				leading++
			}
			messages = append(messages, agentsdk.ConversationModelMessage{})
			copy(messages[leading+1:], messages[leading:])
			messages[leading] = locator
		}
	}
	for _, message := range history {
		messages = append(messages, agentsdk.ConversationModelMessage{Role: message.Role, Content: message.Content, ContentBlocks: cloneConversationContentBlocks(message.ContentBlocks)})
	}
	return messages
}

// These reads come from repositories scoped to the authenticated owner's
// workspace/conversation. Reading their immutable receipts does not reexecute
// the original business tool. Explicit peer/publication reads use their own
// authorization path, not this owner-only snapshot reader.
func (s *ConversationService) authorizeOwnedExecutionSnapshot(ctx context.Context, conversationID string, source persistence.ConversationToolExecution, a agentsdk.ConversationAuthority, recipient string) error {
	if recipient == conversationID {
		return nil
	}
	return s.authorizeCollaborationConversation(ctx, conversationID, "execution_read", a)
}

func (s *ConversationService) authorizeConversationRecord(ctx context.Context, conversationID, runID string, source persistence.ConversationToolExecution, a agentsdk.ConversationAuthority, current map[string]conversationCompiledTool, seen map[string]bool, recipient string) error {
	// Owner-scoped repositories have already authorized this snapshot read.
	// Reading a committed result is not executing its original tool again.
	if recipient == conversationID {
		return nil
	}
	if recipient != conversationID {
		if err := s.authorizeCollaborationConversation(ctx, conversationID, "execution_read", a); err != nil {
			return err
		}
	}
	key := conversationDigest([]any{conversationID, runID, conversationRecordHash(source)})
	if complete, exists := seen[key]; exists {
		if complete {
			return nil
		}
		return conversationFailure("conflict", "result_reference_invalid")
	}
	if len(seen) >= 256 {
		return conversationFailure("bad_request", "result_reference_invalid")
	}
	seen[key] = false
	definition, exists := current[source.Call.Name]
	if !exists {
		return conversationFailure("forbidden", "tool_access_denied")
	}
	if conversationDigest(definition.definition) != conversationDigest(source.Definition) {
		return conversationFailure("conflict", "tool_changed")
	}
	auth, err := s.authorizeConversationTool(ctx, s.executionToolAuthorizer(source.Call.Name), agentsdk.ConversationToolRequest{Authority: a, ConversationID: conversationID, RunID: runID, Step: source.Step, Call: source.Call, Definition: source.Definition})
	if err != nil {
		return err
	}
	if !auth.Granted {
		return conversationFailure("forbidden", "tool_access_denied")
	}
	if source.Result != nil {
		if err = s.authorizeStoredToolResult(ctx, agentsdk.ConversationToolRequest{Authority: a, ConversationID: conversationID, RunID: runID, Step: source.Step, Call: source.Call, Definition: source.Definition}, *source.Result); err != nil {
			return err
		}
	}
	if err = s.reauthorizeReadDependencies(ctx, agentsdk.ConversationRunReference{ConversationID: conversationID, RunID: runID}, source, a, current, seen, recipient); err != nil {
		return err
	}
	seen[key] = true
	return nil
}

func (s *ConversationService) reauthorizeReadDependencies(ctx context.Context, owner agentsdk.ConversationRunReference, source persistence.ConversationToolExecution, a agentsdk.ConversationAuthority, current map[string]conversationCompiledTool, seen map[string]bool, recipient string) error {
	if source.Result == nil || source.Result.Status != "completed" {
		return nil
	}
	if _, known := scheduleResultReadDefinition(source.Call.Name); known {
		_, err := s.sourceAudit(a, recipient).scheduleToolRecord(ctx, owner, source)
		return err
	}
	switch source.Call.Name {
	case "plan_update":
		_, err := s.sourceAudit(a, recipient).planToolRecord(ctx, owner, source)
		return err
	case "history_search", "history_read":
		_, err := s.sourceAudit(a, recipient).record(ctx, agentsdk.ConversationRunReference{}, source)
		return err
	case "task_start", "task_get", "task_list", "task_cancel", "task_resume", "task_update":
		// Task projections contain their own source input, execution and
		// artifacts. A control grant alone cannot release those dependencies.
		_, err := s.sourceAudit(a, recipient).taskToolRecord(ctx, owner, source)
		return err
	case "tool_result_read":
		var previous agentsdk.ConversationResultRead
		if json.Unmarshal([]byte(source.Call.Arguments), &previous) != nil {
			return conversationFailure("conflict", "result_reference_invalid")
		}
		_, err := s.authorizedConversationResult(ctx, previous.Reference, a, current, seen, recipient)
		return err
	case "execution_read":
		repo, ok := s.repo.(persistence.ConversationExecutionReadRepository)
		if !ok {
			return conversationFailure("unavailable", "execution_read_unavailable")
		}
		var previous agentsdk.ConversationExecutionReadResult
		var args agentsdk.ConversationExecutionRead
		if json.Unmarshal(source.Result.Content, &previous) != nil || json.Unmarshal([]byte(source.Call.Arguments), &args) != nil || previous.ConversationID != args.ConversationID || previous.RunID != args.RunID || len(previous.Items) > 5 {
			return conversationFailure("conflict", "execution_reference_invalid")
		}
		if previous.ConversationID != recipient {
			if err := s.authorizeCollaborationConversation(ctx, previous.ConversationID, "execution_read", a); err != nil {
				return err
			}
		}
		if _, err := s.repo.Run(ctx, previous.ConversationID, previous.RunID, a); err != nil {
			return err
		}
		for _, entry := range previous.Items {
			record, err := repo.ReadExecutionCall(ctx, previous.ConversationID, previous.RunID, entry.Step, entry.CallID, a)
			if err != nil {
				return err
			}
			if conversationRecordHash(record) != entry.RecordHash {
				return conversationFailure("conflict", "execution_reference_changed")
			}
			if err = s.authorizeConversationRecord(ctx, previous.ConversationID, previous.RunID, record, a, current, seen, recipient); err != nil {
				return err
			}
		}
	}
	return nil
}

func executionReadFailure(err error) agentsdk.ConversationToolResult {
	var coded *agentsdk.Error
	if errors.As(err, &coded) {
		return personalToolFailure(strings.TrimPrefix(coded.Code, "agent.conversation."))
	}
	return personalToolFailure("execution_read_failed")
}

func (s *ConversationService) readConversationExecution(ctx context.Context, in agentsdk.ConversationToolRequest) agentsdk.ConversationToolResult {
	var args agentsdk.ConversationExecutionRead
	if json.Unmarshal([]byte(in.Call.Arguments), &args) != nil || args.ConversationID == in.ConversationID && args.RunID == in.RunID {
		return personalToolFailure("execution_reference_invalid")
	}
	repo, ok := s.repo.(persistence.ConversationExecutionReadRepository)
	if !ok {
		return personalToolFailure("execution_read_unavailable")
	}
	if args.ConversationID != in.ConversationID {
		if err := s.authorizeCollaborationConversation(ctx, args.ConversationID, "execution_read", in.Authority); err != nil {
			return executionReadFailure(err)
		}
	}
	page, err := repo.ReadExecutionCalls(ctx, args, in.Authority)
	if err != nil {
		return executionReadFailure(err)
	}
	out := agentsdk.ConversationExecutionReadResult{ConversationID: args.ConversationID, RunID: args.RunID, RunStatus: page.RunStatus, Items: []agentsdk.ConversationExecutionEntry{}, NextCursor: page.NextCursor, Complete: page.Complete}
	for _, source := range page.Items {
		if err = s.authorizeOwnedExecutionSnapshot(ctx, args.ConversationID, source, in.Authority, in.ConversationID); err != nil {
			var coded *agentsdk.Error
			if errors.As(err, &coded) && (coded.Class == "forbidden" || coded.Class == "conflict" || coded.Class == "not_found") {
				out.Omitted = true
				continue
			}
			return executionReadFailure(err)
		}
		entry := conversationExecutionEntry(args.ConversationID, args.RunID, source)
		out.Items = append(out.Items, entry)
	}
	result, err := personalToolResult(out)
	if err != nil {
		return executionReadFailure(err)
	}
	if len(result.Content) > in.Definition.MaxOutputBytes {
		return personalToolFailure("execution_read_exceeded")
	}
	return result
}

func conversationExecutionEntry(conversationID, runID string, source persistence.ConversationToolExecution) agentsdk.ConversationExecutionEntry {
	entry := agentsdk.ConversationExecutionEntry{Step: source.Step, CallID: source.Call.ID, Tool: source.Call.Name, RecordHash: conversationRecordHash(source), State: source.State}
	if source.Result != nil {
		entry.Status, entry.ResourceID, entry.ErrorCode = source.Result.Status, source.Result.ResourceID, source.Result.ErrorCode
		entry.Completion = source.Result.Completion
		if source.State == "completed" {
			entry.Reference = &agentsdk.ConversationResultReference{ConversationID: conversationID, RunID: runID, Step: source.Step, CallID: source.Call.ID, SHA256: conversationDigest(source.Result)}
		}
	}
	return entry
}
