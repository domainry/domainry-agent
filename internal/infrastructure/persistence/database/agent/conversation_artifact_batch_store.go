package agent

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationArtifactRecordBatchLimit = 256

type conversationArtifactRecordBatchKey struct {
	id      string
	version int64
}

func (s *ConversationStore) ConversationArtifactRecords(ctx context.Context, requests []dataaccess.ConversationArtifactRecordQuery, authority agentsdk.ConversationAuthority) ([]dataaccess.ConversationArtifactRecordResult, error) {
	if err := conversationAuthority(authority); err != nil {
		return nil, err
	}
	if len(requests) > conversationArtifactRecordBatchLimit {
		return nil, conversationError("bad_request", "artifact_limit")
	}
	results := make([]dataaccess.ConversationArtifactRecordResult, len(requests))
	keys := make([]conversationArtifactRecordBatchKey, len(requests))
	valid := make([]bool, len(requests))
	unique := make([]conversationArtifactRecordBatchKey, 0, len(requests))
	seen := make(map[conversationArtifactRecordBatchKey]bool, len(requests))
	for index, request := range requests {
		results[index].Query = request
		if !personalMemoryKey(request.ArtifactID) || request.Version < 1 || request.Version > 1000 {
			results[index].Err = conversationError("bad_request", "artifact_version_invalid")
			continue
		}
		key := conversationArtifactRecordBatchKey{id: request.ArtifactID, version: request.Version}
		keys[index], valid[index] = key, true
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}
	if len(unique) == 0 {
		return results, nil
	}
	predicates := make([]query.Predicate, 0, len(unique))
	for _, key := range unique {
		predicates = append(predicates, query.And(query.Equal("artifact_id", key.id), query.Equal("version", key.version)))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_artifact_versions").
		Columns("artifact_id", "version", "payload_json").
		Where(query.And(query.Equal("owner_key", conversationOwner(authority)), query.Or(predicates...))).Build()
	if err != nil {
		return nil, fmt.Errorf("build conversation Artifact record batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query conversation Artifact record batch: %w", err)
	}
	records := make(map[conversationArtifactRecordBatchKey]persistence.ConversationArtifactRecord, len(unique))
	for rows.Next() {
		var key conversationArtifactRecordBatchKey
		var raw []byte
		if err = rows.Scan(&key.id, &key.version, &raw); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan conversation Artifact record batch row: %w", err), rows)
		}
		if _, duplicate := records[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "artifact_projection_drift"), rows)
		}
		var record persistence.ConversationArtifactRecord
		if err = unmarshalDurableJSON(raw, &record); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("decode conversation Artifact record batch row: %w", err), rows)
		}
		if record.Artifact.ID != key.id || record.Artifact.Version != key.version {
			return nil, errorsJoinClose(conversationError("conflict", "artifact_projection_drift"), rows)
		}
		records[key] = record
	}
	if err = errorsJoinClose(rows.Err(), rows); err != nil {
		return nil, fmt.Errorf("read conversation Artifact record batch rows: %w", err)
	}
	for index := range results {
		if !valid[index] {
			continue
		}
		record, found := records[keys[index]]
		if !found {
			results[index].Err = conversationError("not_found", "artifact_version_not_found")
			continue
		}
		results[index].Record = record
	}
	return results, nil
}
