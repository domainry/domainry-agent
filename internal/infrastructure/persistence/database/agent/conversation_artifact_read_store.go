package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

type artifactCursor struct {
	Owner, Query    string
	ID              int64
	Created, Cutoff int64
}

func (s *ConversationStore) Artifacts(ctx context.Context, in agentsdk.ConversationArtifactQuery, a agentsdk.ConversationAuthority) (out agentsdk.ConversationArtifactPage, returnErr error) {
	out = agentsdk.ConversationArtifactPage{Items: []agentsdk.ConversationArtifact{}, Complete: true}
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	if in.Limit == 0 {
		in.Limit = 20
	}
	if !executionText(in.Query, 256, false) || len(in.Cursor) > 2048 || in.Limit < 1 || in.Limit > 50 || in.SourceConversationID != "" && !personalMemoryKey(in.SourceConversationID) {
		return out, conversationError("bad_request", "artifact_query_invalid")
	}
	key := in
	key.Cursor = ""
	hash, err := conversationValueHash(key)
	if err != nil {
		return out, fmt.Errorf("hash Artifact query: %w", err)
	}
	owner := conversationOwner(a)
	cursor := artifactCursor{Owner: owner, Query: hash, Cutoff: time.Now().UnixMilli()}
	filters := []query.Predicate{query.Equal("owner_key", owner)}
	if in.Cursor != "" {
		raw, decodeErr := base64.RawURLEncoding.DecodeString(in.Cursor)
		if decodeErr != nil {
			return out, errors.Join(conversationError("bad_request", "artifact_cursor_invalid"), fmt.Errorf("decode Artifact cursor base64: %w", decodeErr))
		}
		if decodeErr = unmarshalDurableJSON(raw, &cursor); decodeErr != nil {
			return out, errors.Join(conversationError("bad_request", "artifact_cursor_invalid"), fmt.Errorf("decode Artifact cursor: %w", decodeErr))
		}
		if cursor.Owner != owner || cursor.Query != hash || cursor.ID < 1 || cursor.Created < 1 || cursor.Cutoff < cursor.Created {
			return out, conversationError("bad_request", "artifact_cursor_invalid")
		}
		filters = append(filters, query.Or(query.LessThan("created_at", cursor.Created), query.And(query.Equal("created_at", cursor.Created), query.LessThan("id", cursor.ID))))
	}
	filters = append(filters, query.LessThanOrEqual("created_at", cursor.Cutoff))
	if in.SourceConversationID != "" {
		filters = append(filters, query.Equal("source_conversation_id", in.SourceConversationID))
	}
	if in.Query != "" {
		filters = append(filters, query.LikeEscaped("search_title", "%"+escapeArtifactTitlePattern(strings.ToLower(in.Query))+"%"))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_artifacts").Columns(conversationArtifactProjectionColumns...).Where(query.And(filters...)).OrderBy(query.Descending("created_at"), query.Descending("id")).Limit(in.Limit + 1).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return out, err
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	for rows.Next() {
		if len(out.Items) >= in.Limit {
			out.Complete = false
			break
		}
		record, scanErr := scanConversationArtifactRecord(rows)
		if scanErr != nil {
			return out, scanErr
		}
		cursor.ID, cursor.Created = record.physicalID, record.artifact.CreatedAt.UnixMilli()
		out.Items = append(out.Items, record.artifact)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if !out.Complete {
		payload, encodeErr := marshalDurableJSON(cursor)
		if encodeErr != nil {
			return out, fmt.Errorf("encode Artifact cursor: %w", encodeErr)
		}
		out.NextCursor = base64.RawURLEncoding.EncodeToString(payload)
	}
	return out, nil
}

func (s *ConversationStore) ArtifactVersions(ctx context.Context, id string, before int64, limit int, a agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactVersions, error) {
	out := agentsdk.ConversationArtifactVersions{Items: []agentsdk.ConversationArtifact{}, Complete: true}
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	if before < 0 || limit < 0 || limit > 50 {
		return out, conversationError("bad_request", "artifact_query_invalid")
	}
	if limit == 0 {
		limit = 20
	}
	head, err := s.artifactHead(ctx, s.store.Database(), id, a)
	if err != nil {
		return out, err
	}
	if before == 0 || before > head.Version+1 {
		before = head.Version + 1
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_artifact_versions").Columns("payload_json").Where(query.And(artifactScope(a, id), query.LessThan("version", before))).OrderBy(query.Descending("version")).Limit(limit + 1).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		if len(out.Items) == limit {
			out.Complete = false
			out.NextBefore = out.Items[len(out.Items)-1].Version
			break
		}
		var raw []byte
		var item persistence.ConversationArtifactRecord
		if err = rows.Scan(&raw); err != nil {
			return out, errorsJoinClose(err, rows)
		}
		if err = unmarshalDurableJSON(raw, &item); err != nil {
			return out, errorsJoinClose(err, rows)
		}
		out.Items = append(out.Items, item.Artifact)
	}
	return out, errorsJoinClose(rows.Err(), rows)
}
