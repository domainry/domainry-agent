package agent

import (
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

var conversationCompactionProjectionColumns = []string{
	"compaction_kind", "compaction_attempt", "compaction_step", "compaction_version",
	"compaction_from_seq", "compaction_through_seq", "compaction_messages",
	"compaction_results", "compaction_intervals", "compaction_before_bytes",
	"compaction_after_bytes", "compaction_rebuild",
}

// conversationCompactionProjection is the physical, payload-free operational
// fact for one compaction event. The event payload remains the immutable audit
// record, but monitoring and Run projections do not need to scan JSON.
type conversationCompactionProjection struct {
	Kind        string
	Attempt     int64
	Step        int64
	Version     int64
	FromSeq     int64
	ThroughSeq  int64
	Messages    int64
	Results     int64
	Intervals   int64
	BeforeBytes int64
	AfterBytes  int64
	Rebuild     bool
}

func newConversationCompactionProjection(eventType string, data map[string]any, expectedAttempt int) (conversationCompactionProjection, error) {
	if eventType != "context.compacted" && eventType != "context.tools_compacted" {
		return conversationCompactionProjection{}, nil
	}
	var event struct {
		Attempt     int    `json:"attempt"`
		Kind        string `json:"kind"`
		Step        int    `json:"step"`
		Version     int    `json:"version"`
		FromSeq     int64  `json:"from_seq"`
		ThroughSeq  int64  `json:"through_seq"`
		Messages    int    `json:"messages"`
		Results     int    `json:"results"`
		Intervals   int    `json:"intervals"`
		BeforeBytes int    `json:"before_bytes"`
		AfterBytes  int    `json:"after_bytes"`
		Rebuild     bool   `json:"rebuild"`
	}
	if err := decodeConversationExecutionProjectionEvent(data, &event); err != nil {
		return conversationCompactionProjection{}, errors.Join(conversationError("bad_request", "context_compaction_event_invalid"), err)
	}
	projection := conversationCompactionProjection{
		Kind: event.Kind, Attempt: int64(event.Attempt), Step: int64(event.Step), Version: int64(event.Version),
		FromSeq: event.FromSeq, ThroughSeq: event.ThroughSeq, Messages: int64(event.Messages),
		Results: int64(event.Results), Intervals: int64(event.Intervals), BeforeBytes: int64(event.BeforeBytes),
		AfterBytes: int64(event.AfterBytes), Rebuild: event.Rebuild,
	}
	if (expectedAttempt > 0 && event.Attempt != expectedAttempt) || event.Attempt <= 0 || event.BeforeBytes <= 0 || event.AfterBytes <= 0 {
		return conversationCompactionProjection{}, conversationError("bad_request", "context_compaction_event_invalid")
	}
	switch eventType {
	case "context.compacted":
		validKind := event.Kind == agentsdk.ConversationCompactionKindHistorySummary || event.Kind == agentsdk.ConversationCompactionKindHistoryRebuild
		if !validKind || event.Step != 0 || event.Version != 0 || event.FromSeq <= 0 || event.ThroughSeq < event.FromSeq || event.Messages <= 0 || event.Results != 0 || event.Intervals != 0 || event.Rebuild != (event.Kind == agentsdk.ConversationCompactionKindHistoryRebuild) || !event.Rebuild && event.AfterBytes >= event.BeforeBytes {
			return conversationCompactionProjection{}, conversationError("bad_request", "context_compaction_event_invalid")
		}
		projection.Step = -1
	case "context.tools_compacted":
		if event.Kind != agentsdk.ConversationCompactionKindExecutionContext || event.Step < 0 || event.Step >= 256 || event.Version != 1 || event.FromSeq != 0 || event.ThroughSeq != 0 || event.Messages != 0 || event.Results < 0 || event.Intervals < 0 || event.Results+event.Intervals < 1 || event.AfterBytes >= event.BeforeBytes || event.Rebuild {
			return conversationCompactionProjection{}, conversationError("bad_request", "context_compaction_event_invalid")
		}
	}
	return projection, nil
}

func (projection conversationCompactionProjection) values() []any {
	return []any{
		projection.Kind, projection.Attempt, projection.Step, projection.Version,
		projection.FromSeq, projection.ThroughSeq, projection.Messages,
		projection.Results, projection.Intervals, projection.BeforeBytes,
		projection.AfterBytes, projection.Rebuild,
	}
}

func (projection *conversationCompactionProjection) scanTargets() []any {
	return []any{
		&projection.Kind, &projection.Attempt, &projection.Step, &projection.Version,
		&projection.FromSeq, &projection.ThroughSeq, &projection.Messages,
		&projection.Results, &projection.Intervals, &projection.BeforeBytes,
		&projection.AfterBytes, &projection.Rebuild,
	}
}

func (projection conversationCompactionProjection) verify(event agentsdk.ConversationEvent) error {
	expected, err := newConversationCompactionProjection(event.Type, event.Data, 0)
	if err != nil {
		return fmt.Errorf("validate conversation compaction event %d payload: %w", event.Seq, err)
	}
	if projection != expected {
		return errors.Join(
			conversationError("conflict", "context_compaction_projection_drift"),
			fmt.Errorf("conversation compaction event %d physical projection drift", event.Seq),
		)
	}
	return nil
}

func (projection conversationCompactionProjection) notice(occurredAt time.Time) (agentsdk.ConversationCompactionNotice, error) {
	if projection.Kind == "" {
		return agentsdk.ConversationCompactionNotice{}, fmt.Errorf("conversation compaction physical projection is missing")
	}
	return agentsdk.ConversationCompactionNotice{
		Kind: projection.Kind, Step: int(projection.Step), FromSeq: projection.FromSeq, ThroughSeq: projection.ThroughSeq,
		Messages: int(projection.Messages), Results: int(projection.Results), Intervals: int(projection.Intervals),
		BeforeBytes: int(projection.BeforeBytes), AfterBytes: int(projection.AfterBytes), Rebuild: projection.Rebuild,
		OccurredAt: occurredAt,
	}, nil
}
