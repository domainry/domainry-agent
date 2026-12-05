package agent

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

var conversationMemoryProjectionColumns = []string{
	"memory_snapshot_id", "memory_content_hash", "memory_present", "memory_frozen_at",
	"memory_candidate_count", "memory_selected_count", "memory_selected_bytes", "memory_degraded",
}

// memorySnapshotPhysicalProjection contains bounded operational facts about
// the immutable Memory input. It deliberately excludes Memory content and
// quality claims that require a gold label or semantic verifier.
type memorySnapshotPhysicalProjection struct {
	SnapshotID     string
	ContentHash    string
	Present        bool
	FrozenAt       int64
	CandidateCount int64
	SelectedCount  int64
	SelectedBytes  int64
	Degraded       bool
}

func projectMemorySnapshot(snapshot *agentsdk.MemoryContextSnapshot) memorySnapshotPhysicalProjection {
	if snapshot == nil {
		return memorySnapshotPhysicalProjection{}
	}
	selectedBytes := int64(0)
	for index := range snapshot.Items {
		selectedBytes += int64(len(snapshot.Items[index].Content))
	}
	candidates := max(len(snapshot.Items), len(snapshot.Receipts))
	degraded := false
	if snapshot.Ranking != nil {
		candidates = max(candidates, snapshot.Ranking.CandidateCount)
		degraded = strings.TrimSpace(snapshot.Ranking.DegradedReason) != ""
	}
	return memorySnapshotPhysicalProjection{
		SnapshotID: snapshot.ID, ContentHash: snapshot.ContentHash, Present: true,
		FrozenAt: snapshot.FrozenAt.UTC().UnixMilli(), CandidateCount: int64(candidates),
		SelectedCount: int64(len(snapshot.Items)), SelectedBytes: selectedBytes, Degraded: degraded,
	}
}

func validateMemorySnapshotProjection(snapshot *agentsdk.MemoryContextSnapshot) error {
	projection := projectMemorySnapshot(snapshot)
	if snapshot == nil {
		return nil
	}
	if strings.TrimSpace(projection.SnapshotID) == "" || strings.TrimSpace(projection.ContentHash) == "" || projection.FrozenAt <= 0 || projection.CandidateCount < projection.SelectedCount || projection.SelectedCount < 0 || projection.SelectedBytes < 0 {
		return fmt.Errorf("memory snapshot physical projection is invalid")
	}
	return nil
}

func (projection memorySnapshotPhysicalProjection) taskValues() []any {
	return []any{
		projection.SnapshotID, projection.ContentHash, projection.Present, projection.FrozenAt,
		projection.CandidateCount, projection.SelectedCount, projection.SelectedBytes, projection.Degraded,
	}
}

type conversationMemorySnapshotPhysicalProjection struct {
	SnapshotID  sql.NullString
	ContentHash sql.NullString
	memorySnapshotPhysicalProjection
}

func newConversationMemorySnapshotPhysicalProjection(snapshot *agentsdk.MemoryContextSnapshot) (conversationMemorySnapshotPhysicalProjection, error) {
	if err := validateMemorySnapshotProjection(snapshot); err != nil {
		return conversationMemorySnapshotPhysicalProjection{}, errors.Join(conversationError("bad_request", "memory_snapshot_invalid"), err)
	}
	metrics := projectMemorySnapshot(snapshot)
	projection := conversationMemorySnapshotPhysicalProjection{memorySnapshotPhysicalProjection: metrics}
	if metrics.Present {
		projection.SnapshotID = sql.NullString{String: metrics.SnapshotID, Valid: true}
		projection.ContentHash = sql.NullString{String: metrics.ContentHash, Valid: true}
	}
	return projection, nil
}

func (projection conversationMemorySnapshotPhysicalProjection) values() []any {
	var snapshotID, contentHash any
	if projection.SnapshotID.Valid {
		snapshotID = projection.SnapshotID.String
	}
	if projection.ContentHash.Valid {
		contentHash = projection.ContentHash.String
	}
	return []any{
		snapshotID, contentHash, projection.Present, projection.FrozenAt,
		projection.CandidateCount, projection.SelectedCount, projection.SelectedBytes, projection.Degraded,
	}
}

func (projection *conversationMemorySnapshotPhysicalProjection) scanTargets() []any {
	return []any{
		&projection.SnapshotID, &projection.ContentHash, &projection.Present, &projection.FrozenAt,
		&projection.CandidateCount, &projection.SelectedCount, &projection.SelectedBytes, &projection.Degraded,
	}
}

func (projection conversationMemorySnapshotPhysicalProjection) validate(snapshot *agentsdk.MemoryContextSnapshot) error {
	expected, err := newConversationMemorySnapshotPhysicalProjection(snapshot)
	if err != nil {
		return err
	}
	if projection != expected {
		return errors.Join(
			conversationError("conflict", "memory_snapshot_projection_drift"),
			fmt.Errorf("conversation memory snapshot physical projection drift"),
		)
	}
	return nil
}
