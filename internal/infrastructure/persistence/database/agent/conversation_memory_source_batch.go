package agent

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-orm/query"
)

const conversationMemorySourceBatchLimit = 256

type conversationMemorySourceKey struct {
	owner, id string
}

// ConversationMemorySources resolves built-in Personal and History Memory
// sources with at most two SQL reads for 1..256 items. Per-item corruption,
// revocation and unsupported providers remain isolated in result.Err.
func (s *ConversationStore) ConversationMemorySources(ctx context.Context, values []enterprisememory.SourceQuery) ([]enterprisememory.SourceResult, error) {
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	results, readErr := s.conversationMemorySources(ctx, tx, values)
	if readErr != nil {
		return nil, errors.Join(readErr, tx.Rollback())
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *ConversationStore) conversationMemorySources(ctx context.Context, db conversationDB, values []enterprisememory.SourceQuery) ([]enterprisememory.SourceResult, error) {
	if len(values) > conversationMemorySourceBatchLimit {
		return nil, conversationError("bad_request", "memory_source_batch_limit_exceeded")
	}
	results := make([]enterprisememory.SourceResult, len(values))
	personal := make(map[conversationMemorySourceKey][]int)
	history := make(map[conversationMemorySourceKey][]int)
	for index, value := range values {
		results[index].Query = value
		if err := conversationAuthority(value.Authority); err != nil {
			results[index].Err = err
			continue
		}
		item := value.Item
		if !personalMemoryKey(item.ID) || !personalMemoryKey(item.ProviderKey) || !personalMemoryKey(item.Revision) {
			results[index].Err = conversationError("bad_request", "memory_source_invalid")
			continue
		}
		key := conversationMemorySourceKey{owner: conversationOwner(value.Authority), id: item.ID}
		switch item.ProviderKey {
		case agentsdk.AgentMemoryProviderPersonal:
			personal[key] = append(personal[key], index)
		case agentsdk.AgentMemoryProviderHistory:
			if !personalMemoryKey(item.Source.SourceID) {
				results[index].Err = conversationError("bad_request", "memory_source_invalid")
				continue
			}
			key.id = item.Source.SourceID
			history[key] = append(history[key], index)
		default:
			results[index].Err = conversationError("forbidden", "memory_source_unverifiable")
		}
	}
	if len(values) == 0 {
		return results, nil
	}
	if len(personal) > 0 {
		predicates := make([]query.Predicate, 0, len(personal))
		for key := range personal {
			predicates = append(predicates, query.And(query.Equal("owner_key", key.owner), query.Equal("memory_id", key.id)))
		}
		statement, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), "_agent_user_memories").
			Columns(conversationMemoryRecordColumns...).Where(query.Or(predicates...)).Build()
		if buildErr != nil {
			return nil, buildErr
		}
		rows, readErr := db.QueryContext(ctx, statement, args...)
		if readErr != nil {
			return nil, readErr
		}
		seen := make(map[conversationMemorySourceKey]bool, len(personal))
		for rows.Next() {
			record, scanErr := scanConversationMemoryRecord(rows)
			if scanErr != nil {
				return nil, errorsJoinClose(scanErr, rows)
			}
			key := conversationMemorySourceKey{owner: record.ownerKey, id: record.memoryID}
			positions, requested := personal[key]
			if !requested || seen[key] {
				return nil, errorsJoinClose(conversationError("conflict", "memory_source_projection_drift"), rows)
			}
			seen[key] = true
			memory, memoryErr := record.memory()
			if memoryErr != nil {
				for _, position := range positions {
					results[position].Err = memoryErr
				}
				continue
			}
			if memory.ID != record.memoryID || memory.Revision != record.revision {
				for _, position := range positions {
					results[position].Err = conversationError("conflict", "memory_source_projection_drift")
				}
				continue
			}
			for _, position := range positions {
				copyValue := memory
				results[position].Memory = &copyValue
			}
		}
		if readErr = rows.Err(); readErr != nil {
			return nil, errorsJoinClose(readErr, rows)
		}
		if readErr = rows.Close(); readErr != nil {
			return nil, readErr
		}
		for key, positions := range personal {
			if seen[key] {
				continue
			}
			for _, position := range positions {
				results[position].Err = conversationError("forbidden", "memory_source_revoked")
			}
		}
	}
	if len(history) > 0 {
		predicates := make([]query.Predicate, 0, len(history))
		for key := range history {
			predicates = append(predicates, query.And(query.Equal("owner_key", key.owner), query.Equal("reference_id", key.id)))
		}
		columns := append([]string{"owner_key"}, conversationMessageRecordColumns...)
		statement, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
			Columns(columns...).
			Where(query.And(query.Equal("item_kind", conversationItemMessage), query.Or(predicates...))).Build()
		if buildErr != nil {
			return nil, buildErr
		}
		rows, readErr := db.QueryContext(ctx, statement, args...)
		if readErr != nil {
			return nil, readErr
		}
		seen := make(map[conversationMemorySourceKey]bool, len(history))
		for rows.Next() {
			var owner string
			var record conversationMessageRecord
			destinations := append([]any{&owner}, record.scanDestinations()...)
			if readErr = rows.Scan(destinations...); readErr != nil {
				return nil, errorsJoinClose(readErr, rows)
			}
			if readErr = record.decode(); readErr != nil {
				return nil, errorsJoinClose(readErr, rows)
			}
			message := record.message
			id, seq := message.ID, message.Seq
			key := conversationMemorySourceKey{owner: owner, id: id}
			positions, requested := history[key]
			if !requested || seen[key] {
				return nil, errorsJoinClose(conversationError("conflict", "memory_source_projection_drift"), rows)
			}
			seen[key] = true
			for _, position := range positions {
				if values[position].Item.Revision != strconv.FormatInt(seq, 10) || values[position].Item.Source.SourceRevision != strconv.FormatInt(seq, 10) {
					results[position].Err = conversationError("forbidden", "memory_source_revoked")
					continue
				}
				copyValue := message
				results[position].Message = &copyValue
			}
		}
		if readErr = rows.Err(); readErr != nil {
			return nil, errorsJoinClose(readErr, rows)
		}
		if readErr = rows.Close(); readErr != nil {
			return nil, readErr
		}
		for key, positions := range history {
			if seen[key] {
				continue
			}
			for _, position := range positions {
				results[position].Err = conversationError("forbidden", "memory_source_revoked")
			}
		}
	}
	return results, nil
}

var _ enterprisememory.SourceBatchReader = (*ConversationStore)(nil)
