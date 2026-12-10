package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type conversationResultPreview struct {
	Representation  string                               `json:"representation"`
	Status          string                               `json:"status"`
	ResourceID      string                               `json:"resource_id,omitempty"`
	ErrorCode       string                               `json:"error_code,omitempty"`
	Reference       agentsdk.ConversationResultReference `json:"reference"`
	TotalBytes      int                                  `json:"total_bytes"`
	JSONPreview     string                               `json:"json_preview"`
	PreviewBytes    int                                  `json:"preview_bytes"`
	ContentComplete bool                                 `json:"content_complete"`
}

// conversationModelTokenEstimator is consumer-owned. Provider Adapters must
// project through the same pure protocol encoder used by invoke; the Harness
// package owns only the generic immutable estimate and context-window values.
type conversationModelTokenEstimator interface {
	EstimateConversationInputTokens(agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error)
	EstimateConversationStepInputTokens(agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error)
}

func conversationModelInputMeasurement(model agentsdk.ConversationModel, in agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	if estimator, ok := model.(conversationModelTokenEstimator); ok {
		estimate, err := estimator.EstimateConversationInputTokens(in)
		if err != nil {
			return harnessports.TokenEstimate{}, err
		}
		if !estimate.Valid() {
			return harnessports.TokenEstimate{}, conversationFailure("unavailable", "model_context_size_invalid")
		}
		return estimate, nil
	}
	if in.ModelCapabilities.ContextTokenLimit > 0 {
		return harnessports.TokenEstimate{}, conversationFailure("unavailable", "model_token_estimator_unavailable")
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	estimate, estimateErr := harnessports.NewTokenEstimate(len(raw), len(raw), false)
	if estimateErr != nil {
		return harnessports.TokenEstimate{}, errors.Join(conversationFailure("unavailable", "model_context_size_invalid"), estimateErr)
	}
	return estimate, nil
}

func conversationContextExceeded(window harnessports.ModelContextWindow) error {
	diagnostic := fmt.Errorf(
		"model context window exceeded: input_bytes=%d byte_limit=%d input_token_upper_bound=%d token_limit=%d reserved_output_tokens=%d reserved_continuation_tokens=%d",
		window.InputBytes(), window.ByteLimit(), window.InputTokenUpperBound(), window.TokenLimit(), window.ReservedOutputTokens(), window.ReservedContinuationTokens(),
	)
	return errors.Join(conversationFailure("rate_limited", "execution_context_exceeded"), diagnostic)
}

func (s *conversationExecutionUseCases) admitConversationModelInput(ctx context.Context, model agentsdk.ConversationModel, in agentsdk.ConversationModelRequest) error {
	estimate, err := conversationModelInputMeasurement(model, in)
	if err != nil {
		return err
	}
	outputTokens := 0
	if limiter, ok := model.(agentsdk.ConversationModelOutputLimiter); ok {
		outputTokens = limiter.ConversationModelMaxOutputTokens()
	}
	window, err := harnessports.NewModelContextWindow(s.conversationContextLimit(ctx), in.ModelCapabilities.ContextTokenLimit, estimate, outputTokens, 0)
	if err != nil {
		return errors.Join(conversationFailure("unavailable", "model_context_size_invalid"), err)
	}
	if !window.Fits() {
		return conversationContextExceeded(window)
	}
	return nil
}

func (s *conversationExecutionUseCases) conversationStepInputBytes(ctx context.Context, in agentsdk.ConversationStepRequest) (int, error) {
	estimate, _, err := s.conversationStepInputMeasurement(ctx, in)
	return estimate.SerializedBytes(), err
}

func (s *conversationExecutionUseCases) conversationStepInputMeasurement(ctx context.Context, in agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, bool, error) {
	model := s.conversationModel(ctx)
	if estimator, ok := model.(conversationModelTokenEstimator); ok {
		estimate, err := estimator.EstimateConversationStepInputTokens(in)
		if err != nil {
			return harnessports.TokenEstimate{}, true, err
		}
		if !estimate.Valid() {
			return harnessports.TokenEstimate{}, true, conversationFailure("unavailable", "model_context_size_invalid")
		}
		return estimate, true, nil
	}
	if meter, ok := model.(agentsdk.ConversationStepInputSizer); ok {
		size, err := meter.ConversationStepInputBytes(in)
		if err != nil {
			return harnessports.TokenEstimate{}, true, err
		}
		estimate, estimateErr := harnessports.NewTokenEstimate(size, size, false)
		if estimateErr != nil {
			return harnessports.TokenEstimate{}, true, errors.Join(conversationFailure("unavailable", "model_context_size_invalid"), estimateErr)
		}
		return estimate, true, nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return harnessports.TokenEstimate{}, false, err
	}
	estimate, estimateErr := harnessports.NewTokenEstimate(len(raw), len(raw), false)
	if estimateErr != nil {
		return harnessports.TokenEstimate{}, false, errors.Join(conversationFailure("unavailable", "model_context_size_invalid"), estimateErr)
	}
	return estimate, false, nil
}

func (s *conversationExecutionUseCases) conversationStepContextWindow(ctx context.Context, in agentsdk.ConversationStepRequest, byteLimit int) (harnessports.ModelContextWindow, bool, error) {
	estimate, providerSerialized, err := s.conversationStepInputMeasurement(ctx, in)
	if err != nil {
		return harnessports.ModelContextWindow{}, providerSerialized, err
	}
	outputTokens := in.MaxOutputTokens
	if limiter, ok := s.conversationModel(ctx).(agentsdk.ConversationModelOutputLimiter); ok && limiter.ConversationModelMaxOutputTokens() > 0 {
		if outputTokens < 1 {
			outputTokens = limiter.ConversationModelMaxOutputTokens()
		} else {
			outputTokens = min(outputTokens, limiter.ConversationModelMaxOutputTokens())
		}
	}
	continuationTokens := 0
	if in.ModelCapabilities.ContextTokenLimit > 0 && in.ModelCapabilities.ProtocolContinuation {
		// Opaque reasoning continuation is emitted within the current output cap
		// and may have to be carried into the next step. Reserve that full cap;
		// this is conservative and has no provider-specific magic multiplier.
		continuationTokens = outputTokens
	}
	window, err := harnessports.NewModelContextWindow(byteLimit, in.ModelCapabilities.ContextTokenLimit, estimate, outputTokens, continuationTokens)
	if err != nil {
		return harnessports.ModelContextWindow{}, providerSerialized, errors.Join(conversationFailure("unavailable", "model_context_size_invalid"), err)
	}
	return window, providerSerialized, nil
}

func (s *conversationExecutionUseCases) finalizeConversationStepContext(ctx context.Context, in agentsdk.ConversationStepRequest, contextLimit int) (agentsdk.ConversationStepRequest, error) {
	updateConversationContextHashes(&in)
	for iteration := 0; iteration < 16; iteration++ {
		stable := true
		contextWindow, exact, err := s.conversationStepContextWindow(ctx, in, contextLimit)
		if err != nil {
			return in, err
		}
		size := contextWindow.InputBytes()
		window := &agentsdk.ConversationContextWindow{LimitBytes: contextLimit, InputBytes: size, PressurePermille: min(1000, size*1000/max(1, contextLimit)), ProviderSerialized: exact}
		if in.ContextWindow == nil || *in.ContextWindow != *window {
			in.ContextWindow = window
			stable = false
		}
		if in.Compaction != nil {
			raw, err := json.Marshal(in)
			if err != nil {
				return in, err
			}
			if in.Compaction.AfterBytes != len(raw) {
				in.Compaction.AfterBytes = len(raw)
				stable = false
			}
		}
		if stable {
			return in, nil
		}
	}
	return in, conversationFailure("unavailable", "model_context_size_invalid")
}

// The first pass compresses only result bodies. Original user messages,
// assistant text, tool calls/arguments and opaque native continuation blocks
// remain byte-identical. If pressure remains, the interval pass below creates
// recoverable server checkpoints. No model is asked to invent a summary of an
// operation's outcome or an unresolved user request.
func (s *conversationExecutionUseCases) compactConversationExecution(ctx context.Context, claim persistence.ConversationClaim, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error) {
	return s.compactConversationExecutionStep(ctx, claim, in, -1)
}

func (s *conversationExecutionUseCases) compactConversationExecutionStep(ctx context.Context, claim persistence.ConversationClaim, in agentsdk.ConversationStepRequest, step int) (agentsdk.ConversationStepRequest, error) {
	var err error
	contextLimit := s.conversationContextLimit(ctx)
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleContextCompacting)
	event.Step = step
	event.ModelKey = s.conversationLifecycleModelKey(ctx)
	event.StepRequest = &in
	decision, err := s.evaluateConversationLifecyclePolicies(ctx, event)
	if err != nil {
		return in, err
	}
	if decision.ContextLimitBytes > 0 {
		contextLimit = min(contextLimit, decision.ContextLimitBytes)
	}
	compactionTarget := contextLimit
	toolCalls := 0
	for _, message := range in.Messages {
		toolCalls += len(message.ToolCalls)
	}
	if len(in.Tools) > 0 && toolCalls < in.MaxToolCalls {
		// The hard provider limit is not a safe compaction target while another
		// tool call is possible. Reserve one typed call/result/decision interval;
		// otherwise a request can fit by a few bytes and its authorized result can
		// never be delivered back to the model (especially tool_result_read pages,
		// which deliberately cannot be replaced by another locator).
		compactionTarget = max(1024, contextLimit-conversationExecutionContinuationHeadroom(contextLimit))
	}
	in, err = s.finalizeConversationStepContext(ctx, in, contextLimit)
	if err != nil {
		return in, err
	}
	original, err := json.Marshal(in)
	if err != nil {
		return in, err
	}
	inputBytes := in.ContextWindow.InputBytes
	hardWindow, _, err := s.conversationStepContextWindow(ctx, in, contextLimit)
	if err != nil {
		return in, err
	}
	storageReady := s.repositoryCapabilities().sources.results != nil
	if !storageReady || !resultReadAvailable(in) {
		if !hardWindow.Fits() {
			return in, conversationContextExceeded(hardWindow)
		}
		return in, nil
	}
	current, err := s.compiledConversationTools(in.Tools)
	if err != nil {
		return in, err
	}
	results := newConversationAuthorizedResultSet(s.conversationExecutionUseCasesDependencies, s.repositoryCapabilities().execution.callBatch, s.toolExecutionAdapters, claim.Authority, claim.Run.ConversationID, current)
	in.Messages = append([]agentsdk.ConversationStepMessage(nil), in.Messages...)
	changed := map[string]bool{}
	// Keep the newest response for the next decision while older results and
	// complete execution intervals can shrink. A requested result page is never
	// replaced by another locator, which would create a read loop.
	for preserveLatest := true; ; preserveLatest = false {
		// Interval compaction removes messages, so all positional protection must
		// be recomputed on every pass from the current slice.
		latestCall, latestResult := -1, -1
		latestReads := map[string]bool{}
		for index, message := range in.Messages {
			if message.Role == "assistant" && len(message.ToolCalls) > 0 {
				latestCall = index
				latestReads = map[string]bool{}
				for _, call := range message.ToolCalls {
					latestReads[call.ID] = call.Name == "tool_result_read"
				}
			}
			if message.Role == "tool" {
				latestResult = index
			}
		}
		for _, limit := range []int{min(8192, compactionTarget/4), 1024, 0} {
			indexes, references := conversationCompactionResultCandidates(in.Messages, latestCall, latestResult, latestReads, preserveLatest, limit)
			if err = results.Load(ctx, references); err != nil {
				return in, err
			}
			for candidate, index := range indexes {
				message := in.Messages[index]
				result, readErr := results.Result(references[candidate])
				if readErr != nil {
					return in, readErr
				}
				preview, err := previewConversationResult(claim, result, *message.ResultReference, limit)
				if err != nil {
					return in, err
				}
				if len(preview) >= len(message.Content) {
					continue
				}
				in.Messages[index].Content = preview
				changed[mustConversationDigest(message.ResultReference)] = true
			}
			if len(changed) > 0 {
				if in.Compaction == nil {
					in.Compaction = &agentsdk.ConversationContextCompaction{Version: 1, BeforeBytes: len(original)}
				}
				in.Compaction.Results = len(changed)
				for n := 0; n < 8; n++ {
					raw, err := json.Marshal(in)
					if err != nil {
						return in, err
					}
					if in.Compaction.AfterBytes == len(raw) {
						break
					}
					in.Compaction.AfterBytes = len(raw)
				}
			}
			inputBytes, err = s.conversationStepInputBytes(ctx, in)
			if err != nil {
				return in, err
			}
			if inputBytes <= compactionTarget {
				finalized, err := s.finalizeConversationStepContext(ctx, in, contextLimit)
				if err != nil {
					return in, err
				}
				window, _, measureErr := s.conversationStepContextWindow(ctx, finalized, contextLimit)
				if measureErr != nil {
					return in, measureErr
				}
				if finalized.ContextWindow.InputBytes <= compactionTarget && window.Fits() && (finalized.Compaction == nil || finalized.Compaction.AfterBytes < finalized.Compaction.BeforeBytes) {
					return finalized, nil
				}
				in = finalized
			}
		}
		if !preserveLatest {
			break
		}
		for {
			compacted, ok, err := s.compactConversationExecutionIntervalsWithResults(ctx, claim, in, len(original), results)
			if err != nil {
				return in, err
			}
			if !ok {
				break
			}
			finalized, err := s.finalizeConversationStepContext(ctx, compacted, contextLimit)
			if err != nil {
				return in, err
			}
			window, _, measureErr := s.conversationStepContextWindow(ctx, finalized, contextLimit)
			if measureErr != nil {
				return in, measureErr
			}
			if finalized.ContextWindow.InputBytes <= compactionTarget && window.Fits() && finalized.Compaction.AfterBytes < finalized.Compaction.BeforeBytes {
				return finalized, nil
			}
			in = finalized
		}
		if in.ContextWindow != nil {
			inputBytes = in.ContextWindow.InputBytes
		} else {
			inputBytes, err = s.conversationStepInputBytes(ctx, in)
			if err != nil {
				return in, err
			}
		}
		// Do not turn a soft reserve target into another retrieval round-trip.
		// Only project the newest result to a locator when the real provider
		// window is exceeded; older intervals have already been compacted above.
		hardWindow, _, err = s.conversationStepContextWindow(ctx, in, contextLimit)
		if err != nil {
			return in, err
		}
		if hardWindow.Fits() {
			break
		}
	}
	// continuation headroom is a compaction target, not a second hard limit.
	// The newest result may be irreducible because the next model decision must
	// consume it. If the request still fits the real provider window, allow that
	// decision; on the following turn the now-old interval becomes archivable.
	finalized, finalizeErr := s.finalizeConversationStepContext(ctx, in, contextLimit)
	if finalizeErr != nil {
		return in, finalizeErr
	}
	hardWindow, _, err = s.conversationStepContextWindow(ctx, finalized, contextLimit)
	if err != nil {
		return in, err
	}
	if hardWindow.Fits() && (finalized.Compaction == nil || finalized.Compaction.AfterBytes < finalized.Compaction.BeforeBytes) {
		return finalized, nil
	}
	return in, conversationContextExceeded(hardWindow)
}

func conversationCompactionResultCandidates(messages []agentsdk.ConversationStepMessage, latestCall, latestResult int, latestReads map[string]bool, preserveLatest bool, limit int) ([]int, []agentsdk.ConversationResultReference) {
	indexes := make([]int, 0, len(messages))
	references := make([]agentsdk.ConversationResultReference, 0, len(messages))
	for index, message := range messages {
		if index > latestCall && latestReads[message.ToolCallID] || preserveLatest && index == latestResult {
			continue
		}
		if message.Role != "tool" || message.ResultReference == nil || len(message.Content) <= limit {
			continue
		}
		indexes = append(indexes, index)
		references = append(references, *message.ResultReference)
	}
	return indexes, references
}

type archivedConversationExecutionCall struct {
	ID              string `json:"call_id"`
	Name            string `json:"tool"`
	Arguments       string `json:"arguments"`
	ArgumentsSHA256 string `json:"arguments_sha256"`
	Status          string `json:"status"`
	ErrorCode       string `json:"error_code,omitempty"`
	ResourceID      string `json:"resource_id,omitempty"`
	ResultSHA256    string `json:"result_sha256"`
}

type archivedConversationExecutionInterval struct {
	Representation string                              `json:"representation"`
	ConversationID string                              `json:"conversation_id"`
	RunID          string                              `json:"run_id"`
	Step           int                                 `json:"step"`
	AssistantText  string                              `json:"assistant_text,omitempty"`
	Calls          []archivedConversationExecutionCall `json:"calls"`
}

// Older completed model/tool intervals can discard opaque provider state and
// inline result bodies after every call/result pair has an authorized immutable
// locator. The compact checkpoint retains exact arguments because execution_read
// exposes execution metadata, not arguments. It also binds arguments and results
// by hash; tool_result_read restores exact result bytes.
func (s *conversationExecutionUseCases) compactConversationExecutionIntervals(ctx context.Context, claim persistence.ConversationClaim, in agentsdk.ConversationStepRequest, before int) (agentsdk.ConversationStepRequest, bool, error) {
	current, err := s.compiledConversationTools(in.Tools)
	if err != nil {
		return in, false, err
	}
	results := newConversationAuthorizedResultSet(s.conversationExecutionUseCasesDependencies, s.repositoryCapabilities().execution.callBatch, s.toolExecutionAdapters, claim.Authority, claim.Run.ConversationID, current)
	return s.compactConversationExecutionIntervalsWithResults(ctx, claim, in, before, results)
}

func (s *conversationExecutionUseCases) compactConversationExecutionIntervalsWithResults(ctx context.Context, claim persistence.ConversationClaim, in agentsdk.ConversationStepRequest, before int, storedResults *conversationAuthorizedResultSet) (agentsdk.ConversationStepRequest, bool, error) {
	latestCall := -1
	for index, message := range in.Messages {
		if message.Role == "assistant" && len(message.ToolCalls) > 0 {
			latestCall = index
		}
	}
	for index := 0; index >= 0 && index < latestCall; index++ {
		message := in.Messages[index]
		if message.Role != "assistant" || len(message.ToolCalls) == 0 || index+len(message.ToolCalls) >= len(in.Messages) {
			continue
		}
		results := make(map[string]agentsdk.ConversationStepMessage, len(message.ToolCalls))
		valid := true
		for offset := 1; offset <= len(message.ToolCalls); offset++ {
			result := in.Messages[index+offset]
			if result.Role != "tool" || result.ResultReference == nil {
				valid = false
				break
			}
			results[result.ToolCallID] = result
		}
		if !valid || len(results) != len(message.ToolCalls) {
			continue
		}
		references := make([]agentsdk.ConversationResultReference, len(message.ToolCalls))
		for callIndex, call := range message.ToolCalls {
			result, found := results[call.ID]
			if !found {
				valid = false
				break
			}
			references[callIndex] = *result.ResultReference
		}
		if !valid {
			continue
		}
		if err := storedResults.Load(ctx, references); err != nil {
			return in, false, err
		}
		archive := archivedConversationExecutionInterval{Representation: "archived_execution_interval", ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, AssistantText: message.Content, Calls: make([]archivedConversationExecutionCall, 0, len(message.ToolCalls))}
		for callIndex, call := range message.ToolCalls {
			result, ok := results[call.ID]
			if !ok {
				valid = false
				break
			}
			// A frozen locator alone is insufficient. Recheck the immutable stored
			// receipt and owner scope before removing the inline body. A locator
			// crossing a conversation boundary additionally rechecks collaboration,
			// current tool definition, and original tool authorization.
			stored, readErr := storedResults.Result(references[callIndex])
			if readErr != nil {
				return in, false, readErr
			}
			item := archivedConversationExecutionCall{ID: call.ID, Name: call.Name, Arguments: call.Arguments, ArgumentsSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(call.Arguments))), Status: stored.Status, ErrorCode: stored.ErrorCode, ResourceID: stored.ResourceID, ResultSHA256: result.ResultReference.SHA256}
			if callIndex == 0 {
				archive.Step = result.ResultReference.Step
			} else if archive.Step != result.ResultReference.Step {
				valid = false
				break
			}
			archive.Calls = append(archive.Calls, item)
		}
		if !valid {
			continue
		}
		content, err := conversationContextObjectContent(conversationContextObjectSpec{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID,
			IDPrefix: "archived-execution", Kind: agentharness.ContextKindDerived, Trust: agentharness.ContextTrustUntrustedData,
			OriginClass: agentharness.ContextOriginDerivedData,
			Locator:     fmt.Sprintf("archived-execution:%s:%d", claim.Run.ID, archive.Step),
			Payload:     archive,
		})
		if err != nil {
			return in, false, fmt.Errorf("compile archived execution context: %w", err)
		}
		replacement := agentsdk.ConversationStepMessage{Role: agentharness.ContextDataRole, Content: content}
		oldRaw, err := json.Marshal(in.Messages[index : index+len(message.ToolCalls)+1])
		if err != nil {
			return in, false, fmt.Errorf("encode archived execution source messages: %w", err)
		}
		newRaw, err := json.Marshal(replacement)
		if err != nil {
			return in, false, fmt.Errorf("encode archived execution replacement: %w", err)
		}
		if len(newRaw) >= len(oldRaw) {
			continue
		}
		messages := append([]agentsdk.ConversationStepMessage(nil), in.Messages[:index]...)
		messages = append(messages, replacement)
		messages = append(messages, in.Messages[index+len(message.ToolCalls)+1:]...)
		in.Messages = messages
		if in.Compaction == nil {
			in.Compaction = &agentsdk.ConversationContextCompaction{Version: 1, BeforeBytes: before}
		}
		in.Compaction.Intervals++
		for iteration := 0; iteration < 8; iteration++ {
			raw, err := json.Marshal(in)
			if err != nil {
				return in, false, err
			}
			if in.Compaction.AfterBytes == len(raw) {
				break
			}
			in.Compaction.AfterBytes = len(raw)
		}
		// Report every net-smaller checkpoint as progress. The caller persists
		// it and re-measures before asking for another interval. Returning false
		// here when the first checkpoint was insufficient would discard it.
		return in, true, nil
	}
	return in, false, nil
}

func previewConversationResult(claim persistence.ConversationClaim, result agentsdk.ConversationToolResult, ref agentsdk.ConversationResultReference, limit int) (string, error) {
	projected, err := conversationToolErrorProjection(result)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(projected)
	if err != nil {
		return "", err
	}
	preview := conversationResultPreview{Representation: "stored_result_preview", Status: projected.Status, ResourceID: projected.ResourceID, ErrorCode: projected.ErrorCode, Reference: ref, TotalBytes: len(raw)}
	kind, trust, originClass := agentharness.ContextKindData, agentharness.ContextTrustUntrustedData, agentharness.ContextOriginToolOutput
	if projected.Status == "failed" || projected.Status == "uncertain" {
		kind, trust, originClass = agentharness.ContextKindError, agentharness.ContextTrustSanitizedError, agentharness.ContextOriginSanitizedError
	}
	encode := func(value conversationResultPreview) ([]byte, error) {
		envelope, envelopeErr := conversationToolContextEnvelope(claim, ref.Step, ref.CallID, &ref, kind, trust, originClass, value)
		if envelopeErr != nil {
			return nil, envelopeErr
		}
		encoded, encodeErr := json.Marshal(envelope)
		if encodeErr != nil {
			return nil, fmt.Errorf("encode tool result preview context: %w", encodeErr)
		}
		return encoded, nil
	}
	best, err := encode(preview)
	if err != nil {
		return "", err
	}
	// Count JSON escaping and framing, not just the unescaped excerpt. A long
	// resource identifier may itself exceed the target; it is retained intact.
	low, high := 0, min(len(raw), limit)
	for low <= high {
		mid := low + (high-low)/2
		end := mid
		for end < len(raw) && end > 0 && !utf8.RuneStart(raw[end]) {
			end--
		}
		preview.JSONPreview, preview.PreviewBytes = string(raw[:end]), end
		encoded, err := encode(preview)
		if err != nil {
			return "", err
		}
		if len(encoded) <= limit {
			best = encoded
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return string(best), nil
}
