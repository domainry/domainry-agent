package memory

import (
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

func ToHarnessItem(item agentsdk.MemoryContextItem) harness.MemoryItem {
	status := strings.TrimSpace(item.Status)
	if status == "" {
		status = harness.MemoryStatusActive
	}
	return harness.MemoryItem{
		ID: item.ID, ProviderKey: item.ProviderKey, Revision: item.Revision, Kind: item.Kind, PartitionKind: item.Scope, PartitionKey: item.ScopeID,
		Title: item.Title, Content: item.Content, AppliesTo: append([]string(nil), item.AppliesTo...), SupersedesID: item.SupersedesID,
		Status: status, DoNotMention: item.DoNotMention, GlobalRelevance: item.Kind == agentsdk.ConversationMemoryKindUserPreference && len(item.AppliesTo) == 0,
		Importance: item.Importance, Confidence: item.Confidence, Relevance: item.Relevance, RelevanceSource: item.RelevanceSource, Uncertainty: item.Uncertainty,
		ValidFrom: pointerMillis(item.ValidFrom), ValidUntil: pointerMillis(item.ValidUntil), LastVerifiedAt: pointerMillis(item.LastVerifiedAt),
		Source: harness.MemorySource{
			ProviderKey: item.Source.ProviderKey, SourceID: item.Source.SourceID, SourceRevision: item.Source.SourceRevision,
			Kind: item.Source.Kind, URI: item.Source.URI, CapturedAt: millis(item.Source.CapturedAt),
		},
		UpdatedAt: millis(item.UpdatedAt),
	}
}

func ToSDKItem(item harness.MemoryItem) agentsdk.MemoryContextItem {
	return agentsdk.MemoryContextItem{
		ID: item.ID, ProviderKey: item.ProviderKey, Revision: item.Revision, Kind: item.Kind, Scope: item.PartitionKind, ScopeID: item.PartitionKey,
		Title: item.Title, Content: item.Content, AppliesTo: append([]string(nil), item.AppliesTo...), SupersedesID: item.SupersedesID,
		Status: item.Status, DoNotMention: item.DoNotMention, Importance: item.Importance, Confidence: item.Confidence,
		Relevance: item.Relevance, RelevanceSource: item.RelevanceSource, Uncertainty: item.Uncertainty,
		ValidFrom: millisPointer(item.ValidFrom), ValidUntil: millisPointer(item.ValidUntil), LastVerifiedAt: millisPointer(item.LastVerifiedAt),
		Source: agentsdk.AgentMemorySource{
			ProviderKey: item.Source.ProviderKey, SourceID: item.Source.SourceID, SourceRevision: item.Source.SourceRevision,
			Kind: item.Source.Kind, URI: item.Source.URI, CapturedAt: fromMillis(item.Source.CapturedAt),
		},
		UpdatedAt: fromMillis(item.UpdatedAt),
	}
}

func ToHarnessSnapshot(snapshot agentsdk.MemoryContextSnapshot, attemptID string) (harness.MemorySnapshot, error) {
	out := harness.MemorySnapshot{
		ID: snapshot.ID, Consumer: snapshot.Consumer, AttemptID: strings.TrimSpace(attemptID),
		QueryHash: harness.Digest(snapshot.QueryHash), ContentHash: harness.Digest(snapshot.ContentHash), FrozenAt: millis(snapshot.FrozenAt),
		Items: make([]harness.MemoryItem, len(snapshot.Items)), Receipts: make([]harness.MemoryReceipt, len(snapshot.Receipts)),
	}
	for index := range snapshot.Items {
		out.Items[index] = ToHarnessItem(snapshot.Items[index])
	}
	for index, receipt := range snapshot.Receipts {
		out.Receipts[index] = harness.MemoryReceipt{
			ProviderKey: receipt.ProviderKey, MemoryID: receipt.MemoryID, Revision: receipt.Revision,
			Decision: receipt.Decision, Reasons: append([]string(nil), receipt.Reasons...), Score: receipt.Score, ContentHash: harness.Digest(receipt.ContentHash),
		}
	}
	if snapshot.Ranking != nil {
		out.Ranking = &harness.MemoryRankingEvidence{
			Ranker: snapshot.Ranking.Ranker, CandidateCount: snapshot.Ranking.CandidateCount, ScoreCount: snapshot.Ranking.ScoreCount,
			ScoresHash: harness.Digest(snapshot.Ranking.ScoresHash), Usage: cloneMap(snapshot.Ranking.Usage),
		}
	}
	if !out.Valid() {
		return harness.MemorySnapshot{}, fmt.Errorf("Enterprise Memory snapshot does not match its Harness identity")
	}
	return out, nil
}

func ToSDKSnapshot(snapshot harness.MemorySnapshot) agentsdk.MemoryContextSnapshot {
	out := agentsdk.MemoryContextSnapshot{
		ID: snapshot.ID, Consumer: snapshot.Consumer, QueryHash: string(snapshot.QueryHash), ContentHash: string(snapshot.ContentHash),
		Items: make([]agentsdk.MemoryContextItem, len(snapshot.Items)), Receipts: make([]agentsdk.MemoryContextReceipt, len(snapshot.Receipts)), FrozenAt: fromMillis(snapshot.FrozenAt),
	}
	for index := range snapshot.Items {
		out.Items[index] = ToSDKItem(snapshot.Items[index])
	}
	for index, receipt := range snapshot.Receipts {
		out.Receipts[index] = agentsdk.MemoryContextReceipt{
			ProviderKey: receipt.ProviderKey, MemoryID: receipt.MemoryID, Revision: receipt.Revision,
			Decision: receipt.Decision, Reasons: append([]string(nil), receipt.Reasons...), Score: receipt.Score, ContentHash: string(receipt.ContentHash),
		}
	}
	if snapshot.Ranking != nil {
		out.Ranking = &agentsdk.MemoryContextRankingEvidence{
			Ranker: snapshot.Ranking.Ranker, CandidateCount: snapshot.Ranking.CandidateCount, ScoreCount: snapshot.Ranking.ScoreCount,
			ScoresHash: string(snapshot.Ranking.ScoresHash), Usage: cloneMap(snapshot.Ranking.Usage),
		}
	}
	return out
}

func pointerMillis(value *time.Time) int64 {
	if value == nil {
		return 0
	}
	return millis(*value)
}

func millis(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UTC().UnixMilli()
}

func millisPointer(value int64) *time.Time {
	if value <= 0 {
		return nil
	}
	result := fromMillis(value)
	return &result
}

func fromMillis(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}

func cloneMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = item
	}
	return out
}
