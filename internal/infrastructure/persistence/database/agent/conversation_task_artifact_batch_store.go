package agent

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const (
	conversationTaskArtifactBatchLimit = 100
	conversationTaskArtifactLimit      = 50
)

type conversationTaskArtifactBatchKey struct {
	conversationID string
	runID          string
}

type conversationRankedArtifactScanner struct {
	scanner conversationRowScanner
	rank    *int
}

func (scanner conversationRankedArtifactScanner) Scan(destinations ...any) error {
	return scanner.scanner.Scan(append(destinations, scanner.rank)...)
}

func (s *ConversationStore) ConversationTaskArtifacts(ctx context.Context, requests []dataaccess.ConversationTaskArtifactQuery) ([]dataaccess.ConversationTaskArtifactResult, error) {
	if len(requests) > conversationTaskArtifactBatchLimit {
		return nil, conversationError("bad_request", "task_artifact_limit_exceeded")
	}
	results := make([]dataaccess.ConversationTaskArtifactResult, len(requests))
	keys := make([]conversationTaskArtifactBatchKey, len(requests))
	valid := make([]bool, len(requests))
	predicates := make([]query.Predicate, 0, len(requests))
	seen := make(map[conversationTaskArtifactBatchKey]bool, len(requests))
	var authority agentsdk.ConversationAuthority
	for index, request := range requests {
		results[index] = dataaccess.ConversationTaskArtifactResult{Query: request, Items: []agentsdk.ConversationArtifact{}, Complete: true}
		if err := conversationAuthority(request.Authority); err != nil {
			results[index].Err = err
			continue
		}
		if !personalMemoryKey(request.ConversationID) || !personalMemoryKey(request.RunID) {
			results[index].Err = conversationError("bad_request", "task_artifact_reference_invalid")
			continue
		}
		if authority.Known && conversationOwner(authority) != conversationOwner(request.Authority) {
			return nil, conversationError("bad_request", "task_artifact_authority_mixed")
		}
		authority = request.Authority
		key := conversationTaskArtifactBatchKey{conversationID: request.ConversationID, runID: request.RunID}
		keys[index], valid[index] = key, true
		if seen[key] {
			continue
		}
		seen[key] = true
		predicates = append(predicates, query.And(query.Equal("source_conversation_id", key.conversationID), query.Equal("source_run_id", key.runID)))
	}
	if len(predicates) == 0 {
		return results, nil
	}
	projections := make([]query.Projection, 0, len(conversationArtifactProjectionColumns)+1)
	for _, column := range conversationArtifactProjectionColumns {
		projections = append(projections, query.Project(query.Column(column)))
	}
	projections = append(projections, query.ProjectAs(query.Over(query.RowNumber(), query.Window().
		PartitionBy(query.Column("source_conversation_id"), query.Column("source_run_id")).
		OrderBy(query.Descending("created_at"), query.Descending("id"))), "row_rank"))
	inner := query.NewSelectBuilder(s.store.Renderer(), "_agent_artifacts").Projections(projections...).Where(query.And(
		query.Equal("owner_key", conversationOwner(authority)), query.Or(predicates...),
	))
	columns := append(append([]string(nil), conversationArtifactProjectionColumns...), "row_rank")
	statement, args, err := query.NewSelectFromSubquery(s.store.Renderer(), inner, "ranked_artifacts").Columns(columns...).
		Where(query.LessThanOrEqual("row_rank", conversationTaskArtifactLimit+1)).
		OrderBy(query.Ascending("source_conversation_id"), query.Ascending("source_run_id"), query.Descending("created_at"), query.Descending("id")).
		Limit(len(seen) * (conversationTaskArtifactLimit + 1)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Task Artifact batch: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task Artifact batch: %w", err)
	}
	items := make(map[conversationTaskArtifactBatchKey][]agentsdk.ConversationArtifact, len(seen))
	for rows.Next() {
		var rank int
		record, scanErr := scanConversationArtifactRecord(conversationRankedArtifactScanner{scanner: rows, rank: &rank})
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation Task Artifact batch: %w", scanErr), rows)
		}
		key := conversationTaskArtifactBatchKey{conversationID: record.artifact.SourceConversationID, runID: record.artifact.SourceRunID}
		if !seen[key] || rank < 1 || rank > conversationTaskArtifactLimit+1 {
			return nil, errorsJoinClose(conversationError("conflict", "artifact_projection_drift"), rows)
		}
		items[key] = append(items[key], record.artifact)
	}
	if err = errorsJoinClose(rows.Err(), rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Task Artifact batch: %w", err)
	}
	for index := range results {
		if !valid[index] {
			continue
		}
		loaded := items[keys[index]]
		if len(loaded) > conversationTaskArtifactLimit {
			results[index].Complete = false
			loaded = loaded[:conversationTaskArtifactLimit]
		}
		results[index].Items = append([]agentsdk.ConversationArtifact(nil), loaded...)
	}
	return results, nil
}

var _ dataaccess.ConversationTaskArtifactBatchReader = (*ConversationStore)(nil)
