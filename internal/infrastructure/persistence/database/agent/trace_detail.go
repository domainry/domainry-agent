package agent

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-foundation/secrets"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	"github.com/domainry/domainry-orm/query"
)

const (
	agentTraceDetailOwner         = "agent"
	agentTraceDetailToolScanLimit = 256
)

type agentTraceRunRecord struct {
	Kind, OwnerKey, ConversationID string
	Payload                        []byte
	Task                           *agentmodel.AgentTaskRun
	Conversation                   *agentsdk.ConversationRun
	Authority                      agentsdk.ConversationAuthority
}

// AgentTraceDetail is the Agent Owner's authoritative sensitive-detail port.
// The first query is always tenant-scoped; subsequent execution rows are
// reachable only through the owner key obtained from that row. Monitor never
// receives a database handle or an unrestricted Agent repository.
func (s *ConversationStore) AgentTraceDetail(ctx context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	if s == nil || s.store == nil || s.store.Database() == nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, nil)
	}
	if err := request.Validate(); err != nil || request.Owner != agentTraceDetailOwner || strings.TrimSpace(request.OwnerExecutionID) == "" {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorInvalid, err)
	}
	if err := principal.Validate(); err != nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorDenied, err)
	}
	record, found, err := s.agentTraceRun(ctx, principal.TenantID, request.OwnerExecutionID)
	if err != nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	if !found {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
	}

	var title string
	var sections []monitoringcontract.TraceDetailSection
	switch record.Kind {
	case agentRunKindConversation:
		title, sections, err = s.conversationTraceDetail(ctx, request, record)
	case agentRunKindTask:
		title, sections, err = taskTraceDetail(request, record)
	default:
		err = monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
	}
	if err != nil {
		return monitoringcontract.TraceDetail{}, err
	}
	return monitoringcontract.TraceDetail{
		ContractVersion: monitoringcontract.TraceDetailContractVersion,
		Owner:           request.Owner, OwnerExecutionID: request.OwnerExecutionID, ContentReference: request.ContentReference,
		SpanKind: request.SpanKind, Title: title, Sections: sections, Redacted: true, RetrievedAt: time.Now().UTC(),
	}, nil
}

func (s *ConversationStore) agentTraceRun(ctx context.Context, tenantID, runID string) (agentTraceRunRecord, bool, error) {
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, strings.TrimSpace(tenantID)).
		Columns("run_kind", "owner_key", "conversation_id", "payload_json", "runtime_id", "authority_tenant_id", "user_id", "role_key").
		Where(query.And(query.In("run_kind", agentRunKindConversation, agentRunKindTask), query.Equal("run_id", strings.TrimSpace(runID)))).Limit(1).Build()
	if err != nil {
		return agentTraceRunRecord{}, false, err
	}
	var record agentTraceRunRecord
	var ownerKey, conversationID sql.NullString
	var runtimeID, authorityTenantID, userID, roleKey sql.NullString
	err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(
		&record.Kind, &ownerKey, &conversationID, &record.Payload,
		&runtimeID, &authorityTenantID, &userID, &roleKey,
	)
	if err == sql.ErrNoRows {
		return agentTraceRunRecord{}, false, nil
	}
	record.OwnerKey, record.ConversationID = ownerKey.String, conversationID.String
	record.Authority = agentsdk.ConversationAuthority{Known: true, RuntimeID: runtimeID.String, TenantID: authorityTenantID.String, UserID: userID.String, RoleKey: roleKey.String}
	if err == nil && record.Kind == agentRunKindConversation {
		run, conversationErr := s.Run(ctx, record.ConversationID, runID, record.Authority)
		if conversationErr != nil {
			return agentTraceRunRecord{}, false, conversationErr
		}
		record.Conversation = &run
	}
	if err == nil && record.Kind == agentRunKindTask {
		run, found, taskErr := NewAgentTaskRunStore(s.store).Get(ctx, tenantID, runID)
		if taskErr != nil {
			return agentTraceRunRecord{}, false, taskErr
		}
		if !found {
			return agentTraceRunRecord{}, false, nil
		}
		record.Task = &run
	}
	return record, err == nil, err
}

func (s *ConversationStore) conversationTraceDetail(ctx context.Context, request monitoringcontract.TraceDetailRequest, record agentTraceRunRecord) (string, []monitoringcontract.TraceDetailSection, error) {
	if record.Conversation == nil || record.Conversation.ID != request.OwnerExecutionID {
		return "", nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, fmt.Errorf("Conversation trace projection is unavailable"))
	}
	run := *record.Conversation
	switch request.SpanKind {
	case "agent":
		if !traceReferenceMatches(request.ContentReference, monitoringmodel.ContentReference("run", run.ID)) {
			return "", nil, traceDetailNotFound()
		}
		sections, err := traceSections(
			jsonSectionValue("run", "Run", map[string]any{
				"status": run.Status, "attempt": run.Attempt, "model": run.Model, "usage": run.Usage, "error_code": run.ErrorCode,
				"metrics": run.Metrics, "started_at": run.StartedAt, "completed_at": run.CompletedAt, "duration_ms": run.DurationMilliseconds,
			}),
		)
		if err != nil {
			return "", nil, err
		}
		if input, found, inputErr := s.conversationInputPayload(ctx, record, -1); inputErr != nil {
			return "", nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, inputErr)
		} else if found {
			section, sectionErr := jsonSectionRaw("input", "Frozen input", input)
			if sectionErr != nil {
				return "", nil, sectionErr
			}
			sections = append(sections, section)
		}
		if run.DraftText != "" {
			section, sectionErr := textSection("output", "Output", run.DraftText)
			if sectionErr != nil {
				return "", nil, sectionErr
			}
			sections = append(sections, section)
		}
		return "Agent conversation run", sections, nil
	case "model":
		if request.Step == nil || request.Attempt == nil || !traceReferenceMatches(request.ContentReference, monitoringmodel.ContentReference("model", run.ID, *request.Step, *request.Attempt)) {
			return "", nil, traceDetailNotFound()
		}
		var attempt *agentsdk.ConversationModelAttempt
		for index := range run.ModelAttempts {
			candidate := &run.ModelAttempts[index]
			if candidate.Step == *request.Step && candidate.Number == *request.Attempt {
				attempt = candidate
				break
			}
		}
		if attempt == nil {
			return "", nil, traceDetailNotFound()
		}
		input, found, err := s.conversationInputPayload(ctx, record, *request.Step)
		if err != nil {
			return "", nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
		}
		values := []traceSectionValue{jsonSectionValue("attempt", "Attempt", attempt)}
		if found {
			values = append(values, jsonSectionRawValue("input", "Frozen input", input))
		}
		if output, outputFound, outputErr := s.conversationModelOutput(ctx, record, run, *request.Step); outputErr != nil {
			return "", nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, outputErr)
		} else if outputFound {
			values = append(values, jsonSectionValue("output", "Model output", output))
		}
		sections, err := traceSections(values...)
		return "Agent model attempt", sections, err
	case "tool":
		if request.Step == nil || request.ContentReference == "" {
			return "", nil, traceDetailNotFound()
		}
		execution, found, err := s.conversationToolDetail(ctx, record, run.ID, *request.Step, request.ContentReference)
		if err != nil {
			return "", nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
		}
		if !found {
			return "", nil, traceDetailNotFound()
		}
		sections, err := traceSections(
			jsonStringSectionValue("arguments", "Arguments", execution.Call.Arguments),
			jsonSectionValue("result", "Result", execution.Result),
			jsonSectionValue("execution", "Execution", map[string]any{"state": execution.State, "tool": execution.Call.Name, "created_at": execution.CreatedAt, "updated_at": execution.UpdatedAt}),
		)
		return "Agent tool call", sections, err
	case "retrieval":
		if !traceReferenceMatches(request.ContentReference, monitoringmodel.ContentReference("retrieval", run.ID)) {
			return "", nil, traceDetailNotFound()
		}
		input, found, err := s.conversationInputPayload(ctx, record, -1)
		if err != nil {
			return "", nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
		}
		if found {
			var modelRequest agentsdk.ConversationModelRequest
			if unmarshalDurableJSON(input, &modelRequest) == nil && modelRequest.MemoryContext != nil {
				sections, sectionErr := traceSections(jsonSectionValue("memory", "Frozen memory context", modelRequest.MemoryContext))
				return "Agent memory retrieval", sections, sectionErr
			}
		}
		sections, sectionErr := traceSections(jsonSectionValue("memory", "Memory evidence", run.Memory))
		return "Agent memory retrieval", sections, sectionErr
	default:
		return "", nil, traceDetailNotFound()
	}
}

func taskTraceDetail(request monitoringcontract.TraceDetailRequest, record agentTraceRunRecord) (string, []monitoringcontract.TraceDetailSection, error) {
	if record.Task == nil || record.Task.ID != request.OwnerExecutionID {
		return "", nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, fmt.Errorf("Task trace projection is unavailable"))
	}
	run := *record.Task
	switch request.SpanKind {
	case "agent":
		if !traceReferenceMatches(request.ContentReference, monitoringmodel.ContentReference("run", run.ID)) {
			return "", nil, traceDetailNotFound()
		}
		sections, err := traceSections(
			jsonSectionValue("input", "Input", run.Input), jsonSectionValue("output", "Output", run.Output),
			jsonSectionValue("run", "Run", map[string]any{"status": run.Status, "outcome": run.Outcome, "attempt": run.Attempt, "last_error_code": run.LastErrorCode, "usage": run.Evidence.Usage, "created_at": run.CreatedAt, "completed_at": run.CompletedAt}),
		)
		return "Agent task run", sections, err
	case "model":
		if request.Step == nil || request.Attempt == nil || !traceReferenceMatches(request.ContentReference, monitoringmodel.ContentReference("model", run.ID, *request.Step, *request.Attempt)) {
			return "", nil, traceDetailNotFound()
		}
		sections, err := traceSections(
			jsonSectionValue("input", "Input", run.Input), jsonSectionValue("output", "Output", run.Output),
			jsonSectionValue("evidence", "Model evidence", map[string]any{"model": run.Evidence.Model, "prompt_version": run.Evidence.PromptVersion, "usage": run.Evidence.Usage, "attempts": run.Attempts}),
		)
		return "Agent task model call", sections, err
	case "tool":
		if request.ContentReference == "" {
			return "", nil, traceDetailNotFound()
		}
		matches := make([]agentmodel.AgentTaskToolInvocationEvidence, 0)
		for _, invocation := range run.Evidence.ToolInvocations {
			if request.ContentReference == monitoringmodel.ContentReference("tool", run.ID, invocation.Tool) {
				matches = append(matches, invocation)
			}
		}
		if len(matches) == 0 {
			return "", nil, traceDetailNotFound()
		}
		sections, err := traceSections(jsonSectionValue("evidence", "Tool invocation evidence", matches))
		return "Agent task tool call", sections, err
	case "retrieval":
		if !traceReferenceMatches(request.ContentReference, monitoringmodel.ContentReference("retrieval", run.ID)) {
			return "", nil, traceDetailNotFound()
		}
		sections, err := traceSections(jsonSectionValue("memory", "Frozen memory context", run.MemoryContext))
		return "Agent task memory retrieval", sections, err
	default:
		return "", nil, traceDetailNotFound()
	}
}

func (s *ConversationStore) conversationInputPayload(ctx context.Context, record agentTraceRunRecord, step int) ([]byte, bool, error) {
	runID, err := recordID(record.Payload)
	if err != nil {
		return nil, false, err
	}
	predicate := query.And(query.Equal("owner_key", record.OwnerKey), query.Equal("conversation_id", record.ConversationID), query.Equal("run_id", runID), query.Equal("step_no", step))
	return s.traceDetailPayload(ctx, conversationStepInputTable, predicate)
}

func (s *ConversationStore) conversationModelOutput(ctx context.Context, record agentTraceRunRecord, run agentsdk.ConversationRun, step int) (any, bool, error) {
	if step == -1 {
		if run.DraftText == "" {
			return nil, false, nil
		}
		return map[string]any{"content": run.DraftText, "model": run.Model, "usage": run.Usage}, true, nil
	}
	predicate := query.And(query.Equal("owner_key", record.OwnerKey), query.Equal("conversation_id", record.ConversationID), query.Equal("run_id", run.ID), query.Equal("step_no", step))
	_, header, found, err := s.readConversationStepHeader(ctx, s.store.Database(), predicate)
	if err != nil || !found {
		return nil, found, err
	}
	return header.Result, header.Result != nil, nil
}

func (s *ConversationStore) conversationToolDetail(ctx context.Context, record agentTraceRunRecord, runID string, step int, reference string) (agentpersistence.ConversationToolExecution, bool, error) {
	predicate := query.And(query.Equal("owner_key", record.OwnerKey), query.Equal("conversation_id", record.ConversationID), query.Equal("run_id", runID), query.Equal("step_no", step))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).Columns(conversationToolRecordColumns...).Where(predicate).Limit(agentTraceDetailToolScanLimit + 1).Build()
	if err != nil {
		return agentpersistence.ConversationToolExecution{}, false, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return agentpersistence.ConversationToolExecution{}, false, err
	}
	count := 0
	for rows.Next() {
		count++
		if count > agentTraceDetailToolScanLimit {
			return agentpersistence.ConversationToolExecution{}, false, errorsJoinClose(fmt.Errorf("Agent trace detail tool scan exceeds bound"), rows)
		}
		execution, scanErr := scanConversationToolRecord(rows)
		if scanErr != nil {
			return execution, false, errorsJoinClose(scanErr, rows)
		}
		if reference == monitoringmodel.ContentReference("tool", runID, step, execution.Call.ID) {
			return execution, true, rows.Close()
		}
	}
	return agentpersistence.ConversationToolExecution{}, false, errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) traceDetailPayload(ctx context.Context, table string, predicate query.Predicate) ([]byte, bool, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).Columns("payload_json").Where(predicate).Limit(1).Build()
	if err != nil {
		return nil, false, err
	}
	var raw []byte
	if err := s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&raw); err == sql.ErrNoRows {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func recordID(raw []byte) (string, error) {
	var identity struct {
		ID string `json:"id"`
	}
	if err := unmarshalDurableJSON(raw, &identity); err != nil {
		return "", fmt.Errorf("decode Agent trace Run identity: %w", err)
	}
	if strings.TrimSpace(identity.ID) == "" {
		return "", fmt.Errorf("Agent trace Run identity is empty")
	}
	return identity.ID, nil
}

func traceReferenceMatches(actual, expected string) bool { return actual == "" || actual == expected }

func traceDetailNotFound() error {
	return monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
}

type traceSectionValue struct {
	key, label string
	value      any
	raw        json.RawMessage
	text       *string
}

func jsonSectionValue(key, label string, value any) traceSectionValue {
	return traceSectionValue{key: key, label: label, value: value}
}
func jsonSectionRawValue(key, label string, value json.RawMessage) traceSectionValue {
	return traceSectionValue{key: key, label: label, raw: value}
}
func jsonStringSectionValue(key, label, value string) traceSectionValue {
	return traceSectionValue{key: key, label: label, text: &value}
}

func traceSections(values ...traceSectionValue) ([]monitoringcontract.TraceDetailSection, error) {
	sections := make([]monitoringcontract.TraceDetailSection, 0, len(values))
	for _, value := range values {
		var section monitoringcontract.TraceDetailSection
		var err error
		switch {
		case value.text != nil:
			section, err = jsonOrTextSection(value.key, value.label, *value.text)
		case value.raw != nil:
			section, err = jsonSectionRaw(value.key, value.label, value.raw)
		default:
			section, err = jsonSection(value.key, value.label, value.value)
		}
		if err != nil {
			return nil, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
		}
		sections = append(sections, section)
	}
	return sections, nil
}

func jsonSectionRaw(key, label string, raw json.RawMessage) (monitoringcontract.TraceDetailSection, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return monitoringcontract.TraceDetailSection{}, err
	}
	return jsonSection(key, label, value)
}

func jsonSection(key, label string, value any) (monitoringcontract.TraceDetailSection, error) {
	redacted := redactAgentTraceValue(value)
	payload, err := json.Marshal(redacted)
	if err != nil {
		return monitoringcontract.TraceDetailSection{}, err
	}
	originalBytes, truncated := int64(len(payload)), false
	if len(payload) > monitoringcontract.TraceDetailMaxSectionBytes {
		digest := sha256.Sum256(payload)
		payload, err = json.Marshal(map[string]any{
			"truncated": true, "original_bytes": originalBytes, "content_sha256": hex.EncodeToString(digest[:]),
		})
		if err != nil {
			return monitoringcontract.TraceDetailSection{}, err
		}
		truncated = true
	}
	return completedSection(key, label, monitoringcontract.TraceDetailMediaTypeJSON, payload, originalBytes, truncated), nil
}

func redactAgentTraceValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			normalized := strings.ToLower(strings.TrimSpace(key))
			if secrets.IsSensitiveKey(key) || normalized == "provider_state" || normalized == "raw_evidence" || normalized == "lease_owner" || normalized == "fence" {
				out[key] = secrets.Redacted
				continue
			}
			out[key] = redactAgentTraceValue(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = redactAgentTraceValue(item)
		}
		return out
	case string:
		return secrets.RedactText(typed)
	default:
		return value
	}
}

func jsonOrTextSection(key, label, value string) (monitoringcontract.TraceDetailSection, error) {
	var decoded any
	if json.Unmarshal([]byte(value), &decoded) == nil {
		return jsonSection(key, label, decoded)
	}
	return textSection(key, label, value)
}

func textSection(key, label, value string) (monitoringcontract.TraceDetailSection, error) {
	redacted := secrets.RedactText(value)
	originalBytes, truncated := int64(len(redacted)), false
	if len(redacted) > 16<<10 {
		runes := []rune(redacted)
		if len(runes) > 8<<10 {
			redacted = string(runes[:8<<10])
		}
		truncated = true
	}
	payload, err := json.Marshal(redacted)
	if err != nil {
		return monitoringcontract.TraceDetailSection{}, err
	}
	return completedSection(key, label, monitoringcontract.TraceDetailMediaTypeText, payload, originalBytes, truncated), nil
}

func completedSection(key, label, mediaType string, payload []byte, originalBytes int64, truncated bool) monitoringcontract.TraceDetailSection {
	digest := sha256.Sum256(payload)
	return monitoringcontract.TraceDetailSection{
		Key: key, Label: label, MediaType: mediaType, Content: payload, PayloadSHA256: hex.EncodeToString(digest[:]),
		OriginalBytes: originalBytes, Truncated: truncated, RedactionLabels: []string{"credential"},
	}
}
