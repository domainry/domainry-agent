package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type executionInputSizingModel struct {
	agentsdk.ConversationModel
	inputBytes int
	err        error
}

type executionMessageSizingModel struct{ agentsdk.ConversationModel }

type boundedTokenModel struct {
	*capabilityTestModel
	bytes, tokens int
}

func (model *boundedTokenModel) EstimateConversationInputTokens(agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return harnessports.NewTokenEstimate(model.bytes, model.tokens, false)
}

func (model *boundedTokenModel) EstimateConversationStepInputTokens(agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return harnessports.NewTokenEstimate(model.bytes, model.tokens, false)
}

func (*executionMessageSizingModel) ConversationStepInputBytes(in agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(in.Messages)
	return len(raw), err
}

type executionIntervalRepository struct {
	persistence.ConversationRepository
	records     map[string]persistence.ConversationToolExecution
	batchReads  int
	singleReads int
}

func (r *executionIntervalRepository) ConversationResult(_ context.Context, ref agentsdk.ConversationResultReference, _ agentsdk.ConversationAuthority) (persistence.ConversationToolExecution, error) {
	r.singleReads++
	return r.records[ref.CallID], nil
}

func (r *executionIntervalRepository) ConversationExecutionCalls(_ context.Context, queries []dataaccess.ConversationExecutionCallQuery) ([]dataaccess.ConversationExecutionCallResult, error) {
	r.batchReads++
	results := make([]dataaccess.ConversationExecutionCallResult, len(queries))
	for index, query := range queries {
		record, found := r.records[query.CallID]
		if !found {
			results[index] = dataaccess.ConversationExecutionCallResult{Query: query, Err: conversationFailure("not_found", "tool_call_not_found")}
			continue
		}
		results[index] = dataaccess.ConversationExecutionCallResult{Query: query, Record: record}
	}
	return results, nil
}

type executionIntervalHost struct {
	definitions    []agentsdk.ConversationToolDefinition
	granted        bool
	authorizations int
}

func (h *executionIntervalHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return h.definitions, nil
}

func (h *executionIntervalHost) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	h.authorizations++
	return agentsdk.ConversationToolAuthorization{Granted: h.granted, Revision: "current-policy"}, nil
}

func (*executionIntervalHost) InvokeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, nil
}

func (*executionIntervalHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, nil
}

func (m *executionInputSizingModel) ConversationStepInputBytes(agentsdk.ConversationStepRequest) (int, error) {
	return m.inputBytes, m.err
}

func TestModelContextAdmissionReservesOutputAndProtocolContinuationTokens(t *testing.T) {
	base := &capabilityTestModel{capabilities: agentsdk.ConversationModelCapabilities{ContextTokenLimit: 4096, ProtocolContinuation: true}}
	model := &boundedTokenModel{capabilityTestModel: base, bytes: 1024, tokens: 2049}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{model: model, options: ConversationOptions{ContextBytes: 8192}}})
	request := agentsdk.ConversationStepRequest{ModelCapabilities: base.capabilities, MaxOutputTokens: 1024}
	window, _, err := service.conversationStepContextWindow(t.Context(), request, service.options.ContextBytes)
	if err != nil || window.Fits() {
		t.Fatalf("input plus output and continuation reserve exceeded token context: window=%+v err=%v", window, err)
	}
	model.tokens = 2048
	window, _, err = service.conversationStepContextWindow(t.Context(), request, service.options.ContextBytes)
	if err != nil || !window.Fits() {
		t.Fatalf("exact token boundary should fit: window=%+v err=%v", window, err)
	}
	model.bytes = service.options.ContextBytes + 1
	window, _, err = service.conversationStepContextWindow(t.Context(), request, service.options.ContextBytes)
	if err != nil || window.Fits() {
		t.Fatalf("token fit bypassed byte hard limit: window=%+v err=%v", window, err)
	}
}

func TestExecutionInputSizerPreservesFrozenMetadataAndRetainsConservativeFallback(t *testing.T) {
	meter := &executionInputSizingModel{inputBytes: 512}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{model: meter, options: ConversationOptions{ContextBytes: 4096}}})
	in := agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "Original request"}}, Tools: []agentsdk.ConversationToolDefinition{{Key: "clock", OutputSchema: json.RawMessage(`{"description":"` + strings.Repeat("unsent-policy", 6000) + `"}`)}}, ContextSources: []agentsdk.ConversationRunReference{{ConversationID: "original", RunID: "original-proof"}}}
	out, err := s.compactConversationExecution(t.Context(), persistence.ConversationClaim{}, in)
	if err != nil || !reflect.DeepEqual(in.Messages, out.Messages) || !reflect.DeepEqual(in.Tools, out.Tools) || !reflect.DeepEqual(in.ContextSources, out.ContextSources) || out.ContextWindow == nil || out.ContextWindow.InputBytes != 512 || !out.ContextWindow.ProviderSerialized {
		t.Fatal("provider budget stripped or rewrote frozen source/policy metadata", out.ContextWindow, err)
	}
	meter.inputBytes = s.options.ContextBytes + 1
	if _, err = s.compactConversationExecution(t.Context(), persistence.ConversationClaim{}, in); err == nil {
		t.Fatal("actual provider input exceeded unchanged context budget")
	}
	meter.inputBytes = 0
	if _, err = s.compactConversationExecution(t.Context(), persistence.ConversationClaim{}, in); err == nil {
		t.Fatal("invalid provider measurement disabled context checks")
	}
	meter.err = conversationFailure("conflict", "model_changed")
	if _, err = s.compactConversationExecution(t.Context(), persistence.ConversationClaim{}, in); err != meter.err {
		t.Fatal("input measurement error was lost", err)
	}
	s.model = nil
	if _, err = s.compactConversationExecution(t.Context(), persistence.ConversationClaim{}, in); err == nil {
		t.Fatal("model without measurement port bypassed conservative snapshot bound")
	}
}

func TestResultPreviewPreservesOutcomeAndBoundsEscapedUnicode(t *testing.T) {
	for _, status := range []string{"completed", "failed", "pending"} {
		content, _ := json.Marshal(map[string]string{"details": strings.Repeat("中文\n\"\\", 4000)})
		result := agentsdk.ConversationToolResult{Status: status, ResourceID: "resource-waiting-review", ErrorCode: "known-error", Content: content}
		ref := agentsdk.ConversationResultReference{ConversationID: "c", RunID: "r", CallID: "call", SHA256: mustConversationDigest(result)}
		claim := persistence.ConversationClaim{Authority: agentsdk.ConversationAuthority{TenantID: "tenant"}, Run: agentsdk.ConversationRun{ID: ref.RunID, ConversationID: ref.ConversationID}}
		for _, budget := range []int{1024, 2048, 8192} {
			text, err := previewConversationResult(claim, result, ref, budget)
			if err != nil || len(text) > budget || !json.Valid([]byte(text)) {
				t.Fatalf("preview budget=%d bytes=%d err=%v", budget, len(text), err)
			}
			var preview conversationResultPreview
			projected, projectionErr := conversationToolErrorProjection(result)
			if projectionErr != nil {
				t.Fatal(projectionErr)
			}
			if json.Unmarshal([]byte(text), &preview) != nil || preview.ContentComplete || preview.Status != status || preview.ErrorCode != projected.ErrorCode || preview.ResourceID != projected.ResourceID || preview.Reference != ref || !utf8.ValidString(preview.JSONPreview) || preview.PreviewBytes != len(preview.JSONPreview) {
				t.Fatal("preview changed an outcome or lost a resource")
			}
			full, marshalErr := json.Marshal(projected)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			if preview.TotalBytes != len(full) || !strings.HasPrefix(string(full), preview.JSONPreview) || preview.PreviewBytes == 0 {
				t.Fatal("excerpt is not a real prefix of the full stored result")
			}
		}
	}
}

func TestResultLocatorWithoutExcerptRetainsExactOutcomeAndReadReference(t *testing.T) {
	result := agentsdk.ConversationToolResult{Status: "failed", ResourceID: "pending-review", ErrorCode: "operation-failed", Content: json.RawMessage(`{"observed":"original result"}`)}
	ref := agentsdk.ConversationResultReference{ConversationID: "conversation", RunID: "run", Step: 7, CallID: "original-call", SHA256: mustConversationDigest(result)}
	claim := persistence.ConversationClaim{Authority: agentsdk.ConversationAuthority{TenantID: "tenant"}, Run: agentsdk.ConversationRun{ID: ref.RunID, ConversationID: ref.ConversationID}}
	text, err := previewConversationResult(claim, result, ref, 0)
	var preview conversationResultPreview
	if err != nil || json.Unmarshal([]byte(text), &preview) != nil {
		t.Fatal("minimal locator is not valid result data", text, err)
	}
	projected, projectionErr := conversationToolErrorProjection(result)
	if projectionErr != nil {
		t.Fatal(projectionErr)
	}
	full, marshalErr := json.Marshal(projected)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if preview.Reference != ref || preview.Status != projected.Status || preview.ResourceID != projected.ResourceID || preview.ErrorCode != projected.ErrorCode || preview.TotalBytes != len(full) || preview.JSONPreview != "" || preview.PreviewBytes != 0 || preview.ContentComplete || preview.Representation != "stored_result_preview" {
		t.Fatal("minimal locator changed the observed outcome or implied complete content", preview)
	}
}

func TestContextCompactionPersistsOnlyANetSmallerFrozenSnapshot(t *testing.T) {
	definition := agentsdk.ConversationToolDefinition{
		Key: "record_read", Version: "1", Description: "Read one record", ActionKey: "records.read", Effect: "read", Idempotency: "natural",
		InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: 1000, MaxOutputBytes: 65536,
	}
	call := agentsdk.ConversationToolCall{ID: "record", Name: definition.Key, Arguments: `{}`}
	result := agentsdk.ConversationToolResult{Status: "completed", ResourceID: "record", Content: json.RawMessage(`{"body":"` + strings.Repeat("x", 8000) + `"}`)}
	ref := &agentsdk.ConversationResultReference{ConversationID: "conversation", RunID: "run", Step: 0, CallID: call.ID, SHA256: mustConversationDigest(result)}
	raw, err := json.Marshal(struct {
		agentsdk.ConversationToolResult
		Reference *agentsdk.ConversationResultReference `json:"reference"`
	}{result, ref})
	if err != nil {
		t.Fatal(err)
	}
	input := agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "user", Content: "read the current record"},
			{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{call}},
			{Role: "tool", ToolCallID: call.ID, Content: string(raw), ResultReference: ref},
		},
		Tools:          []agentsdk.ConversationToolDefinition{definition, agentsdk.ConversationToolResultReadDefinition()},
		ModelIdentity:  agentsdk.ConversationModelIdentity{Provider: "test", Protocol: "test", Model: "test", Fingerprint: "model-v1"},
		IdempotencyKey: "net-smaller", MaxOutputBytes: 4096, MaxArgumentBytes: 4096, MaxToolCalls: 8,
	}
	repo := &executionIntervalRepository{records: map[string]persistence.ConversationToolExecution{
		call.ID: {Step: ref.Step, State: "completed", Definition: definition, Call: call, Result: &result},
	}}
	host := &executionIntervalHost{definitions: input.Tools, granted: true}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo, model: &executionMessageSizingModel{}, options: ConversationOptions{ContextBytes: 8 * 1024, ToolHost: host}}})
	claim := persistence.ConversationClaim{Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}, Run: agentsdk.ConversationRun{ID: "run", ConversationID: "conversation"}}
	compacted, err := s.compactConversationExecution(t.Context(), claim, input)
	if err != nil || compacted.Compaction == nil || compacted.Compaction.Results != 1 || compacted.Compaction.AfterBytes >= compacted.Compaction.BeforeBytes || compacted.ContextWindow == nil || compacted.ContextWindow.InputBytes > compacted.ContextWindow.LimitBytes {
		t.Fatal("compaction persisted a non-shrinking or invalid frozen snapshot", compacted.Compaction, compacted.ContextWindow, err)
	}
	var preview conversationResultPreview
	if json.Unmarshal([]byte(compacted.Messages[2].Content), &preview) != nil || preview.Reference != *ref || preview.Status != result.Status || preview.PreviewBytes >= 2048 {
		t.Fatal("net-shrinking retry lost the result locator", compacted.Messages[2].Content)
	}
}

func TestCompletedExecutionIntervalCompactionKeepsCorrectionsAndImmutableResults(t *testing.T) {
	definition := agentsdk.ConversationToolDefinition{
		Key: "record_read", Version: "1", Description: "Read one record", ActionKey: "records.read", Effect: "read", Idempotency: "natural",
		InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: 1000, MaxOutputBytes: 65536,
	}
	oldCall := agentsdk.ConversationToolCall{ID: "old", Name: definition.Key, Arguments: `{"quarter":"Q3"}`}
	latestCall := agentsdk.ConversationToolCall{ID: "latest", Name: definition.Key, Arguments: `{"quarter":"Q2"}`}
	oldResult := agentsdk.ConversationToolResult{Status: "completed", ResourceID: "old-record", Content: json.RawMessage(`{"rows":"` + strings.Repeat("old-result-body", 900) + `"}`)}
	latestResult := agentsdk.ConversationToolResult{Status: "completed", ResourceID: "current-record", Content: json.RawMessage(`{"rows":"` + strings.Repeat("latest", 100) + `"}`)}
	oldRef := &agentsdk.ConversationResultReference{ConversationID: "conversation", RunID: "run", Step: 0, CallID: oldCall.ID, SHA256: mustConversationDigest(oldResult)}
	latestRef := &agentsdk.ConversationResultReference{ConversationID: "conversation", RunID: "run", Step: 1, CallID: latestCall.ID, SHA256: mustConversationDigest(latestResult)}
	resultMessage := func(call agentsdk.ConversationToolCall, result agentsdk.ConversationToolResult, ref *agentsdk.ConversationResultReference) agentsdk.ConversationStepMessage {
		raw, err := json.Marshal(struct {
			agentsdk.ConversationToolResult
			Reference *agentsdk.ConversationResultReference `json:"reference"`
		}{result, ref})
		if err != nil {
			t.Fatal(err)
		}
		return agentsdk.ConversationStepMessage{Role: "tool", ToolCallID: call.ID, Content: string(raw), ResultReference: ref}
	}
	latestMessage := resultMessage(latestCall, latestResult, latestRef)
	input := agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "system", Content: "stable current task agreement"},
			{Role: "user", Content: "initial request"},
			{Role: "assistant", Content: "old assistant conclusion", ToolCalls: []agentsdk.ConversationToolCall{oldCall}, ProviderState: json.RawMessage(`{"reasoning_content":"` + strings.Repeat("opaque-old", 1200) + `"}`)},
			resultMessage(oldCall, oldResult, oldRef),
			{Role: "user", Content: "correction: use Q2, not Q3"},
			{Role: "assistant", Content: "current tool request", ToolCalls: []agentsdk.ConversationToolCall{latestCall}, ProviderState: json.RawMessage(`{"reasoning_content":"current-state"}`)},
			latestMessage,
		},
		Tools:            []agentsdk.ConversationToolDefinition{definition, agentsdk.ConversationToolResultReadDefinition()},
		ModelIdentity:    agentsdk.ConversationModelIdentity{Provider: "test", Protocol: "test", Model: "test", Fingerprint: "model-v1"},
		IdempotencyKey:   "step-2",
		MaxOutputBytes:   4096,
		MaxArgumentBytes: 4096,
		MaxToolCalls:     8,
	}
	repo := &executionIntervalRepository{records: map[string]persistence.ConversationToolExecution{
		oldCall.ID: {Step: oldRef.Step, State: "completed", Definition: definition, Call: oldCall, Result: &oldResult},
	}}
	host := &executionIntervalHost{definitions: input.Tools, granted: true}
	meter := &executionMessageSizingModel{}
	initialBytes, _ := meter.ConversationStepInputBytes(input)
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo, model: meter, options: ConversationOptions{ContextBytes: initialBytes - 5000, ToolHost: host}}})
	raw, _ := json.Marshal(input)
	claim := persistence.ConversationClaim{Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}, Run: agentsdk.ConversationRun{ID: "run", ConversationID: "conversation"}}
	progressOptions := s.options
	progressOptions.ContextBytes = 1
	progressService := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo, model: meter, options: progressOptions}})
	progress, progressed, err := progressService.compactConversationExecutionIntervals(t.Context(), claim, input, len(raw))
	if err != nil || !progressed || progress.Compaction == nil || progress.Compaction.Intervals != 1 {
		t.Fatal("net-smaller interval progress was discarded before the full budget could be reached", progress.Compaction, err)
	}
	compacted, ok, err := s.compactConversationExecutionIntervals(t.Context(), claim, input, len(raw))
	if err != nil || !ok || compacted.Compaction == nil || compacted.Compaction.Intervals != 1 || compacted.Compaction.AfterBytes >= compacted.Compaction.BeforeBytes {
		t.Fatal("old completed interval did not compact into a recoverable checkpoint", compacted.Compaction, err)
	}
	t.Logf("execution_interval before_bytes=%d after_bytes=%d ratio=%.2fx", compacted.Compaction.BeforeBytes, compacted.Compaction.AfterBytes, float64(compacted.Compaction.BeforeBytes)/float64(compacted.Compaction.AfterBytes))
	encoded, _ := json.Marshal(compacted.Messages)
	if strings.Contains(string(encoded), "opaque-old") || !strings.Contains(string(encoded), "old assistant conclusion") || !strings.Contains(string(encoded), "correction: use Q2, not Q3") {
		t.Fatal("interval compaction lost required history or retained opaque state")
	}
	var archive archivedConversationExecutionInterval
	for _, message := range compacted.Messages {
		var candidate archivedConversationExecutionInterval
		if json.Unmarshal([]byte(message.Content), &candidate) == nil && candidate.Representation == "archived_execution_interval" {
			if message.Role != agentharness.ContextDataRole {
				t.Fatalf("archived execution was promoted to protocol role %q", message.Role)
			}
			fragment, decodeErr := agentharness.DecodeContextDataFragment([]byte(message.Content))
			if decodeErr != nil || fragment.Kind() != agentharness.ContextKindDerived || fragment.Trust() != agentharness.ContextTrustUntrustedData || fragment.Origin().Class != agentharness.ContextOriginDerivedData {
				t.Fatalf("archived execution lost derived trust metadata: fragment=%+v err=%v", fragment, decodeErr)
			}
			archive = candidate
		}
	}
	argumentsSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(oldCall.Arguments)))
	if archive.Representation != "archived_execution_interval" || archive.ConversationID != claim.Run.ConversationID || archive.RunID != claim.Run.ID || archive.Step != oldRef.Step || archive.AssistantText != "old assistant conclusion" || len(archive.Calls) != 1 || archive.Calls[0].ID != oldCall.ID || archive.Calls[0].Name != oldCall.Name || archive.Calls[0].Arguments != oldCall.Arguments || archive.Calls[0].ArgumentsSHA256 != argumentsSHA || archive.Calls[0].ResultSHA256 != oldRef.SHA256 {
		t.Fatal("recoverable archive changed the original call", archive)
	}
	var savedLatest *agentsdk.ConversationStepMessage
	for index := range compacted.Messages {
		if compacted.Messages[index].ToolCallID == latestCall.ID {
			savedLatest = &compacted.Messages[index]
		}
	}
	if savedLatest == nil || !reflect.DeepEqual(*savedLatest, latestMessage) || host.authorizations != 0 {
		t.Fatal("latest result changed or compaction reauthorized old data", savedLatest, host.authorizations)
	}

	host.granted = false
	if _, compacted, err := s.compactConversationExecutionIntervals(t.Context(), claim, input, len(raw)); err != nil || !compacted || host.authorizations != 0 {
		t.Fatal("historical snapshot compaction queried revoked business access", err)
	}
}

func TestExecutionIntervalCompactionBatchesImmutableResultReads(t *testing.T) {
	definition := agentsdk.ConversationToolDefinition{
		Key: "record_read", Version: "1", Description: "Read records", ActionKey: "records.read", Effect: "read", Idempotency: "natural",
		InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: 1000, MaxOutputBytes: 65536,
	}
	for _, size := range []int{1, 10, 100, 300} {
		t.Run(fmt.Sprintf("results_%d", size), func(t *testing.T) {
			calls := make([]agentsdk.ConversationToolCall, size)
			messages := make([]agentsdk.ConversationStepMessage, 1, size+3)
			records := make(map[string]persistence.ConversationToolExecution, size)
			for index := 0; index < size; index++ {
				call := agentsdk.ConversationToolCall{ID: fmt.Sprintf("call-%03d", index), Name: definition.Key, Arguments: fmt.Sprintf(`{"record":%d}`, index)}
				result := agentsdk.ConversationToolResult{Status: "completed", ResourceID: call.ID, Content: json.RawMessage(`{"body":"` + strings.Repeat("stored-result-", 200) + `"}`)}
				reference := &agentsdk.ConversationResultReference{ConversationID: "conversation", RunID: "run", Step: 0, CallID: call.ID, SHA256: mustConversationDigest(result)}
				calls[index] = call
				records[call.ID] = persistence.ConversationToolExecution{Step: 0, State: "completed", Definition: definition, Call: call, Result: &result}
				messages = append(messages, agentsdk.ConversationStepMessage{Role: "tool", ToolCallID: call.ID, Content: string(result.Content), ResultReference: reference})
			}
			messages[0] = agentsdk.ConversationStepMessage{Role: "assistant", Content: "older batch", ToolCalls: calls}
			messages = append(messages,
				agentsdk.ConversationStepMessage{Role: "user", Content: "continue"},
				agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "latest", Name: definition.Key, Arguments: `{}`}}},
			)
			input := agentsdk.ConversationStepRequest{Messages: messages, Tools: []agentsdk.ConversationToolDefinition{definition, agentsdk.ConversationToolResultReadDefinition()}}
			repo := &executionIntervalRepository{records: records}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo}})
			claim := persistence.ConversationClaim{Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}, Run: agentsdk.ConversationRun{ID: "run", ConversationID: "conversation"}}
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			compacted, changed, err := service.compactConversationExecutionIntervals(t.Context(), claim, input, len(raw))
			expectedBatches := (size + conversationResultRecordBatchChunk - 1) / conversationResultRecordBatchChunk
			if err != nil || !changed || compacted.Compaction == nil || compacted.Compaction.Intervals != 1 {
				t.Fatalf("batch interval was not compacted: changed=%v compaction=%+v err=%v", changed, compacted.Compaction, err)
			}
			if repo.batchReads != expectedBatches || repo.singleReads != 0 {
				t.Fatalf("result reads were not bounded batches: size=%d batch_reads=%d expected=%d single_reads=%d", size, repo.batchReads, expectedBatches, repo.singleReads)
			}
		})
	}
}
