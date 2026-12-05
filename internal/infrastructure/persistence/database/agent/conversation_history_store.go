package agent

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-orm/query"
)

type historyCursor struct {
	Owner, Query string
	Before       int64
}

func historyPrefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func historyMatchExcerpt(text, needle string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}
	position := strings.Index(strings.ToLower(text), strings.ToLower(needle))
	if position < 0 {
		return historyPrefix(text, limit)
	}
	start := max(0, position-limit/4)
	end := min(len(text), start+limit)
	if end == len(text) {
		start = max(0, end-limit)
	}
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	excerpt := strings.TrimSpace(text[start:end])
	if start > 0 {
		excerpt = "…" + excerpt
	}
	if end < len(text) {
		excerpt += "…"
	}
	return excerpt
}

func (s *ConversationStore) SearchHistory(ctx context.Context, in agentsdk.ConversationHistorySearch, a agentsdk.ConversationAuthority) (agentsdk.ConversationHistorySearchResult, error) {
	out := agentsdk.ConversationHistorySearchResult{Items: []agentsdk.ConversationHistoryHit{}}
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	if !executionText(in.Query, 256, true) || len(in.ConversationID) > 96 || in.Limit < 0 || in.Limit > 20 || len(in.Cursor) > 2048 {
		return out, conversationError("bad_request", "history_query_invalid")
	}
	if in.Limit == 0 {
		in.Limit = 10
	}
	var after, before time.Time
	var err error
	if in.After != "" {
		after, err = time.Parse(time.RFC3339, in.After)
		if err != nil {
			return out, conversationError("bad_request", "history_query_invalid")
		}
	}
	if in.Before != "" {
		before, err = time.Parse(time.RFC3339, in.Before)
		if err != nil {
			return out, conversationError("bad_request", "history_query_invalid")
		}
	}
	if !after.IsZero() && !before.IsZero() && !before.After(after) {
		return out, conversationError("bad_request", "history_query_invalid")
	}
	if in.ConversationID != "" {
		if _, err = s.Get(ctx, in.ConversationID, a); err != nil {
			return out, err
		}
	}
	keyInput := in
	keyInput.Cursor = ""
	hash, err := conversationValueHash(keyInput)
	if err != nil {
		return out, fmt.Errorf("hash Conversation history query: %w", err)
	}
	owner := conversationOwner(a)
	predicate := query.Equal("owner_key", owner)
	if in.ConversationID != "" {
		predicate = query.And(predicate, query.Equal("conversation_id", in.ConversationID))
	}
	if in.Cursor != "" {
		raw, decodeErr := base64.RawURLEncoding.DecodeString(in.Cursor)
		var cursor historyCursor
		if decodeErr != nil {
			return out, errors.Join(conversationError("bad_request", "history_cursor_invalid"), fmt.Errorf("decode Conversation history cursor base64: %w", decodeErr))
		}
		if decodeErr = unmarshalDurableJSON(raw, &cursor); decodeErr != nil {
			return out, errors.Join(conversationError("bad_request", "history_cursor_invalid"), fmt.Errorf("decode Conversation history cursor: %w", decodeErr))
		}
		if cursor.Owner != owner || cursor.Query != hash || cursor.Before < 1 {
			return out, conversationError("bad_request", "history_cursor_invalid")
		}
		predicate = query.And(predicate, query.LessThan("id", cursor.Before))
	}
	normalized := strings.ToLower(strings.Join(strings.Fields(in.Query), " "))
	term := strings.NewReplacer("~", "~~", "%", "~%", "_", "~_").Replace(normalized)
	predicate = query.And(predicate, query.Equal("item_kind", conversationItemMessage), query.LikeEscaped("search_text", "%"+term+"%"))
	if !after.IsZero() {
		predicate = query.And(predicate, query.GreaterThanOrEqual("created_at", after.UnixMilli()))
	}
	if !before.IsZero() {
		predicate = query.And(predicate, query.LessThan("created_at", before.UnixMilli()))
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Columns(conversationMessageRecordColumns...).Where(predicate).OrderBy(query.Descending("id")).Limit(in.Limit + 1).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return out, err
	}
	last := int64(0)
	more := false
	for rows.Next() {
		if len(out.Items) >= in.Limit {
			more = true
			break
		}
		record, scanErr := scanConversationMessageRecord(rows)
		if scanErr != nil {
			return out, errorsJoinClose(scanErr, rows)
		}
		message := record.message
		if message.Role != "user" {
			return out, errorsJoinClose(fmt.Errorf("history search returned non-indexable Message role %q", message.Role), rows)
		}
		if !strings.Contains(conversationMessageSearchText(message), normalized) {
			return out, errorsJoinClose(fmt.Errorf("history search physical predicate drift for Message %q", message.ID), rows)
		}
		last = record.physicalID
		out.Items = append(out.Items, agentsdk.ConversationHistoryHit{ConversationID: message.ConversationID, MessageID: message.ID, RunID: message.RunID, Seq: message.Seq, Role: message.Role, Excerpt: historyMatchExcerpt(message.Content, in.Query, 1024), CreatedAt: message.CreatedAt})
	}
	if err = rows.Err(); err != nil {
		return out, errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return out, err
	}
	out.Complete = !more
	if more {
		payload, encodeErr := marshalDurableJSON(historyCursor{Owner: owner, Query: hash, Before: last})
		if encodeErr != nil {
			return out, fmt.Errorf("encode history cursor: %w", encodeErr)
		}
		out.NextCursor = base64.RawURLEncoding.EncodeToString(payload)
	}
	return out, nil
}

func (s *ConversationStore) RecentMemoryHistory(ctx context.Context, excludeConversationID string, limit int, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationHistoryHit, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	excludeConversationID = strings.TrimSpace(excludeConversationID)
	if len(excludeConversationID) > 96 || limit < 1 || limit > 128 {
		return nil, conversationError("bad_request", "history_query_invalid")
	}
	predicate := query.And(
		query.Equal("owner_key", conversationOwner(a)), query.Equal("item_kind", conversationItemMessage),
		query.In("message_role", "user", "assistant"), query.Equal("message_has_content", true),
	)
	if excludeConversationID != "" {
		predicate = query.And(predicate, query.NotEqual("conversation_id", excludeConversationID))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Columns(conversationMessageRecordColumns...).Where(predicate).OrderBy(query.Descending("id")).Limit(limit).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	out := make([]agentsdk.ConversationHistoryHit, 0, limit)
	for rows.Next() {
		record, scanErr := scanConversationMessageRecord(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		message := record.message
		out = append(out, agentsdk.ConversationHistoryHit{ConversationID: message.ConversationID, MessageID: message.ID, RunID: message.RunID, Seq: message.Seq, Role: message.Role, Excerpt: historyPrefix(message.Content, 256), CreatedAt: message.CreatedAt})
	}
	return out, errorsJoinClose(rows.Err(), rows)
}

// MemoryHistory resolves the complete History Provider candidate collection in
// one SQL statement. Multiple lexical terms become one OR predicate; hybrid
// recent candidates share the same query and are ordered after lexical hits.
func (s *ConversationStore) MemoryHistory(ctx context.Context, input enterprisememory.HistoryQuery, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationHistoryHit, error) {
	return s.memoryHistory(ctx, s.store.Database(), input, a)
}

func (s *ConversationStore) memoryHistory(ctx context.Context, database conversationDB, input enterprisememory.HistoryQuery, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationHistoryHit, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	if len(input.Terms) > 4 || len(input.ExcludeConversationID) > 96 || input.Limit < 1 || input.Limit > agentsdk.AgentMemoryMaxRankItems {
		return nil, conversationError("bad_request", "history_query_invalid")
	}
	matches := make([]query.Predicate, 0, len(input.Terms))
	normalizedTerms := make([]string, 0, len(input.Terms))
	seen := map[string]struct{}{}
	for _, value := range input.Terms {
		normalized := strings.ToLower(strings.Join(strings.Fields(value), " "))
		if !executionText(normalized, 256, true) {
			return nil, conversationError("bad_request", "history_query_invalid")
		}
		if _, duplicate := seen[normalized]; duplicate {
			continue
		}
		seen[normalized] = struct{}{}
		normalizedTerms = append(normalizedTerms, normalized)
		term := strings.NewReplacer("~", "~~", "%", "~%", "_", "~_").Replace(normalized)
		matches = append(matches, query.LikeEscaped("search_text", "%"+term+"%"))
	}
	if len(matches) == 0 && !input.IncludeRecent {
		return []agentsdk.ConversationHistoryHit{}, nil
	}
	predicate := query.And(
		query.Equal("owner_key", conversationOwner(a)), query.Equal("item_kind", conversationItemMessage),
		query.In("message_role", "user", "assistant"), query.Equal("message_has_content", true),
	)
	if input.ExcludeConversationID != "" {
		predicate = query.And(predicate, query.NotEqual("conversation_id", input.ExcludeConversationID))
	}
	orders := []query.Order{query.Descending("id")}
	if len(matches) != 0 {
		matchAny := query.Or(matches...)
		if !input.IncludeRecent {
			predicate = query.And(predicate, matchAny)
		} else {
			// PostgreSQL resolves untyped CASE branch parameters as text in this
			// ORDER BY shape. Explicit numeric casts keep the rank physical and
			// prevent SQLite's dynamic typing from hiding a production bind error.
			rank := query.CaseWhen(matchAny, query.Cast(query.Value(0), "BIGINT")).Else(query.Cast(query.Value(1), "BIGINT"))
			orders = []query.Order{query.AscendingExpression(rank), query.Descending("id")}
		}
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Columns(conversationMessageRecordColumns...).Where(predicate).OrderBy(orders...).Limit(input.Limit).Build()
	if err != nil {
		return nil, fmt.Errorf("build conversation History Memory query: %w", err)
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query conversation History Memory: %w", err)
	}
	out := make([]agentsdk.ConversationHistoryHit, 0, input.Limit)
	for rows.Next() {
		record, scanErr := scanConversationMessageRecord(rows)
		if scanErr != nil {
			return nil, errors.Join(scanErr, rows.Close())
		}
		message := record.message
		excerpt := historyPrefix(message.Content, 256)
		lowerContent := strings.ToLower(message.Content)
		for _, term := range normalizedTerms {
			if strings.Contains(lowerContent, term) {
				excerpt = historyMatchExcerpt(message.Content, term, 1024)
				break
			}
		}
		out = append(out, agentsdk.ConversationHistoryHit{ConversationID: message.ConversationID, MessageID: message.ID, RunID: message.RunID, Seq: message.Seq, Role: message.Role, Excerpt: excerpt, CreatedAt: message.CreatedAt})
	}
	if err = rows.Err(); err != nil {
		return nil, errors.Join(err, rows.Close())
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *ConversationStore) HistoryMessage(ctx context.Context, conversationID, messageID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationMessage, error) {
	var out agentsdk.ConversationMessage
	if _, err := s.Get(ctx, conversationID, a); err != nil {
		return out, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(query.And(conversationItemScope(a, conversationID, conversationItemMessage), query.Equal("reference_id", messageID))).Build()
	if err != nil {
		return out, err
	}
	record, err := scanConversationMessageRecord(s.store.Database().QueryRowContext(ctx, q, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, conversationError("not_found", "message_not_found")
		}
		return out, err
	}
	return record.message, nil
}
