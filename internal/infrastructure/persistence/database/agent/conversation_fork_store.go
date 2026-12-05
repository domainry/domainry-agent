package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func validConversationForkSeed(seed persistence.ConversationForkSeed) bool {
	if seed.Version != agentsdk.ConversationTrajectoryVersion || !personalMemoryKey(seed.Source.ConversationID) || !personalMemoryKey(seed.Source.RunID) || seed.Source.BeforeStep != 0 || seed.BoundaryEventSeq < 1 || len(seed.SourceSHA256) != 64 || seed.CreatedAt.IsZero() || len(seed.Messages) == 0 || len(seed.Messages) > 4096 {
		return false
	}
	raw, err := marshalDurableJSON(seed)
	if err != nil || len(raw) > 4*1024*1024 {
		return false
	}
	for _, message := range seed.Messages {
		if (message.Role != "system" && message.Role != "user" && message.Role != "assistant") || !validStoredConversationContent(message.Role, message.Content, message.ContentBlocks, "", true) {
			return false
		}
		for _, block := range message.ContentBlocks {
			if block.Image != nil && (block.Image.Source == nil || *block.Image.Source != seed.Source) {
				return false
			}
		}
	}
	return true
}

var conversationForkRecordColumns = []string{
	"owner_key", "conversation_id", "source_conversation_id", "source_run_id", "source_event_seq",
	"snapshot_version", "source_sha256", "message_count", "created_at", "payload_json",
}

type conversationForkScanner interface{ Scan(...any) error }

func scanConversationForkSeed(scanner conversationForkScanner) (persistence.ConversationForkSeed, error) {
	var ownerKey, conversationID, sourceConversationID, sourceRunID, sourceSHA256 string
	var sourceEventSeq, snapshotVersion, messageCount, createdAt int64
	var raw []byte
	if err := scanner.Scan(&ownerKey, &conversationID, &sourceConversationID, &sourceRunID, &sourceEventSeq, &snapshotVersion, &sourceSHA256, &messageCount, &createdAt, &raw); err != nil {
		return persistence.ConversationForkSeed{}, err
	}
	var seed persistence.ConversationForkSeed
	if err := unmarshalDurableJSON(raw, &seed); err != nil {
		return persistence.ConversationForkSeed{}, errors.Join(conversationError("conflict", "fork_snapshot_changed"), fmt.Errorf("decode Conversation Fork snapshot: %w", err))
	}
	if ownerKey == "" || conversationID == "" || !validConversationForkSeed(seed) ||
		sourceConversationID != seed.Source.ConversationID || sourceRunID != seed.Source.RunID || sourceEventSeq != seed.BoundaryEventSeq ||
		snapshotVersion != int64(seed.Version) || sourceSHA256 != seed.SourceSHA256 || messageCount != int64(len(seed.Messages)) || createdAt != seed.CreatedAt.UnixMilli() {
		return persistence.ConversationForkSeed{}, conversationError("conflict", "fork_snapshot_changed")
	}
	return seed, nil
}

func (s *ConversationStore) ForkConversation(ctx context.Context, in agentsdk.ConversationForkRequest, seed persistence.ConversationForkSeed, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	var out agentsdk.Conversation
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	if !personalMemoryKey(in.ClientID) || !executionText(in.Title, 512, true) || in.AgentID != "" && !personalMemoryKey(in.AgentID) || !validConversationForkSeed(seed) {
		return out, conversationError("bad_request", "fork_invalid")
	}
	requestHash, err := conversationValueHash([]any{"fork", in, seed.Source, seed.BoundaryEventSeq, seed.SourceSHA256})
	if err != nil {
		return out, fmt.Errorf("hash Conversation Fork request: %w", err)
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		stored, savedHash, err := readConversationProjection(ctx, tx, s.store.Renderer(), query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("client_id", in.ClientID)))
		if err == nil {
			out = stored
			if savedHash != requestHash || out.Fork == nil || out.Fork.ConversationID != seed.Source.ConversationID || out.Fork.RunID != seed.Source.RunID || out.Fork.BoundaryEventSeq != seed.BoundaryEventSeq {
				return conversationError("conflict", "idempotency_conflict")
			}
			q, values, buildErr := query.NewSelectBuilder(s.store.Renderer(), conversationForkTable).Columns(conversationForkRecordColumns...).Where(query.And(conversationScope(a, out.ID))).Build()
			if buildErr != nil {
				return buildErr
			}
			storedSeed, scanErr := scanConversationForkSeed(tx.QueryRowContext(ctx, q, values...))
			if scanErr != nil {
				return scanErr
			}
			equal, compareErr := conversationValuesEqual(storedSeed, seed)
			if compareErr != nil {
				return fmt.Errorf("compare Conversation Fork snapshot: %w", compareErr)
			}
			if !equal {
				return conversationError("conflict", "fork_snapshot_changed")
			}
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		row, err := s.runRow(ctx, tx, seed.Source.ConversationID, seed.Source.RunID, a)
		if err != nil {
			return err
		}
		if row.Run.Status != "completed" || row.EventSeq != seed.BoundaryEventSeq || row.Run.AssistantMessageID == "" || row.Run.BackgroundTask != nil {
			return conversationError("conflict", "fork_boundary_unstable")
		}
		source, err := s.get(ctx, tx, seed.Source.ConversationID, a)
		if err != nil {
			return err
		}
		if source.DelegationID != "" {
			return conversationError("conflict", "fork_source_invalid")
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		origin := &agentsdk.ConversationForkOrigin{ConversationID: seed.Source.ConversationID, RunID: seed.Source.RunID, BoundaryEventSeq: seed.BoundaryEventSeq, CreatedAt: now}
		title := strings.TrimSpace(in.Title)
		titleOrigin, titleStatus := conversationTitleState(title)
		out = agentsdk.Conversation{ID: conversationID("conv_"), AgentID: in.AgentID, Fork: origin, Title: title, TitleOrigin: titleOrigin, TitleStatus: titleStatus, RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: a.UserID, MemoryEnabled: source.MemoryEnabled, MemoryPreference: source.MemoryPreference, Revision: 1, CreatedAt: now, UpdatedAt: now}
		q, values, err := setConversationInsertProjection(query.NewInsertBuilder(s.store.Renderer(), "_agent_conversations"), conversationOwner(a), in.ClientID, requestHash, out.ID, out).Build()
		if err = conversationExec(ctx, tx, q, values, err); err != nil {
			return err
		}
		q, values, err = query.NewInsertBuilder(s.store.Renderer(), conversationForkTable).Columns(conversationForkRecordColumns...).Values(
			conversationOwner(a), out.ID, seed.Source.ConversationID, seed.Source.RunID, seed.BoundaryEventSeq,
			seed.Version, seed.SourceSHA256, len(seed.Messages), seed.CreatedAt.UnixMilli(), conversationJSONParam(seed),
		).Build()
		return conversationExec(ctx, tx, q, values, err)
	})
	return out, err
}

func (s *ConversationStore) ConversationForkSeed(ctx context.Context, conversationID string, a agentsdk.ConversationAuthority) (persistence.ConversationForkSeed, bool, error) {
	var out persistence.ConversationForkSeed
	if err := conversationAuthority(a); err != nil {
		return out, false, err
	}
	if !personalMemoryKey(conversationID) {
		return out, false, conversationError("bad_request", "fork_invalid")
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationForkTable).Columns(conversationForkRecordColumns...).Where(conversationScope(a, conversationID)).Build()
	if err != nil {
		return out, false, err
	}
	out, err = scanConversationForkSeed(s.store.Database().QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	return out, true, nil
}

var _ persistence.ConversationForkRepository = (*ConversationStore)(nil)
