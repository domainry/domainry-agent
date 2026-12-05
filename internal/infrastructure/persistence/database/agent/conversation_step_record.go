package agent

import (
	"fmt"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

// conversationStepRecordColumns is the authoritative physical projection of
// a model step header. The frozen transcript/catalog live in their own tables;
// payload_json retains only result value fields used for exact replay.
var conversationStepRecordColumns = []string{
	"owner_key", "conversation_id", "run_id", "step_no",
	"input_hash", "tools_hash", "result_present", "finish_reason", "tool_call_count", "interactive_terminal",
	"max_output_bytes", "max_argument_bytes", "max_tool_calls", "max_parallel_tools",
	"created_at", "updated_at", "payload_json",
}

type conversationStepRecordScanner interface {
	Scan(...any) error
}

type conversationStepRecord struct {
	ownerKey, conversationID, runID, inputHash, toolsHash, finishReason string
	step, resultPresent, toolCallCount, interactiveTerminal             int
	maxOutputBytes, maxArgumentBytes, maxToolCalls, maxParallelTools    int
	createdAt, updatedAt                                                int64
	payload                                                             []byte
}

const conversationStepPayloadVersion = 1

type conversationStepPayload struct {
	Version int                            `json:"version"`
	Result  *conversationStepResultPayload `json:"result,omitempty"`
}

type conversationStepResultPayload struct {
	Message sdk.ConversationStepMessage `json:"message"`
	Model   string                      `json:"model"`
	Usage   map[string]any              `json:"usage,omitempty"`
}

func encodeConversationStepPayload(header executionStepHeader) ([]byte, error) {
	payload := conversationStepPayload{Version: conversationStepPayloadVersion}
	if header.Result != nil {
		payload.Result = &conversationStepResultPayload{Message: header.Result.Message, Model: header.Result.Model, Usage: header.Result.Usage}
	}
	raw, err := marshalDurableJSON(payload)
	if err != nil {
		return nil, fmt.Errorf("encode Conversation execution step %d cold payload: %w", header.Number, err)
	}
	return raw, nil
}

func conversationStepResultProjection(header executionStepHeader) (present int, finishReason string, toolCallCount int) {
	if header.Result == nil {
		return 0, "", 0
	}
	return 1, header.Result.FinishReason, len(header.Result.Message.ToolCalls)
}

func conversationStepResultPhysicalValid(present int, finishReason string, toolCallCount int) bool {
	if present == 0 {
		return finishReason == "" && toolCallCount == 0
	}
	return finishReason == "stop" && toolCallCount == 0 || finishReason == "tool_calls" && toolCallCount > 0
}

func conversationBoolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func conversationStepRecordValues(ownerKey, conversationID, runID string, step int, header executionStepHeader, raw []byte) []any {
	resultPresent, finishReason, toolCallCount := conversationStepResultProjection(header)
	return []any{
		ownerKey, conversationID, runID, step,
		header.InputHash, header.ToolsHash, resultPresent, finishReason, toolCallCount, conversationBoolInt(header.InteractiveTerminal),
		header.MaxOutputBytes, header.MaxArgumentBytes, header.MaxToolCalls, header.MaxParallelTools,
		header.CreatedAt.UnixMilli(), header.UpdatedAt.UnixMilli(), raw,
	}
}

func conversationStepImmutablePredicate(header executionStepHeader) query.Predicate {
	return query.And(
		query.Equal("input_hash", header.InputHash),
		query.Equal("tools_hash", header.ToolsHash),
		query.Equal("max_output_bytes", header.MaxOutputBytes),
		query.Equal("max_argument_bytes", header.MaxArgumentBytes),
		query.Equal("max_tool_calls", header.MaxToolCalls),
		query.Equal("max_parallel_tools", header.MaxParallelTools),
		query.Equal("created_at", header.CreatedAt.UnixMilli()),
	)
}

func scanConversationStepRecord(scanner conversationStepRecordScanner) (conversationStepRecord, executionStepHeader, error) {
	var physical conversationStepRecord
	err := scanner.Scan(
		&physical.ownerKey, &physical.conversationID, &physical.runID, &physical.step,
		&physical.inputHash, &physical.toolsHash, &physical.resultPresent, &physical.finishReason, &physical.toolCallCount, &physical.interactiveTerminal,
		&physical.maxOutputBytes, &physical.maxArgumentBytes, &physical.maxToolCalls, &physical.maxParallelTools,
		&physical.createdAt, &physical.updatedAt, &physical.payload,
	)
	if err != nil {
		return physical, executionStepHeader{}, err
	}
	var payload conversationStepPayload
	if err = unmarshalDurableJSON(physical.payload, &payload); err != nil {
		return physical, executionStepHeader{}, fmt.Errorf("decode Conversation execution step %d cold payload: %w", physical.step, err)
	}
	if payload.Version != conversationStepPayloadVersion || physical.resultPresent != 0 && physical.resultPresent != 1 ||
		physical.interactiveTerminal != 0 && physical.interactiveTerminal != 1 ||
		!conversationStepResultPhysicalValid(physical.resultPresent, physical.finishReason, physical.toolCallCount) ||
		physical.resultPresent == 0 && payload.Result != nil ||
		physical.resultPresent == 1 && payload.Result == nil {
		return physical, executionStepHeader{}, conversationError("conflict", "step_projection_invalid")
	}
	header := executionStepHeader{
		Number: physical.step, InteractiveTerminal: physical.interactiveTerminal == 1,
		InputHash: physical.inputHash, ToolsHash: physical.toolsHash,
		MaxOutputBytes: physical.maxOutputBytes, MaxArgumentBytes: physical.maxArgumentBytes,
		MaxToolCalls: physical.maxToolCalls, MaxParallelTools: physical.maxParallelTools,
		CreatedAt: time.UnixMilli(physical.createdAt).UTC(), UpdatedAt: time.UnixMilli(physical.updatedAt).UTC(),
	}
	if payload.Result != nil {
		if len(payload.Result.Message.ToolCalls) != physical.toolCallCount {
			return physical, executionStepHeader{}, conversationError("conflict", "step_projection_invalid")
		}
		header.Result = &sdk.ConversationStepResult{
			Message: payload.Result.Message, FinishReason: physical.finishReason, Model: payload.Result.Model, Usage: payload.Result.Usage,
		}
	}
	return physical, header, nil
}
