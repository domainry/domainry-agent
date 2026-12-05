package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-orm/query"
)

func (s *ConversationStore) Summary(ctx context.Context, id string, a agentsdk.ConversationAuthority) (agentsdk.ConversationSummary, error) {
	var out agentsdk.ConversationSummary
	c, err := s.Get(ctx, id, a)
	if err != nil || c.SummaryID == "" {
		return out, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns("payload_json").Where(query.And(conversationItemScope(a, id, conversationItemSummary), query.Equal("reference_id", c.SummaryID))).Build()
	if err != nil {
		return out, err
	}
	var raw []byte
	if err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&raw); err != nil {
		return out, err
	}
	err = unmarshalDurableJSON(raw, &out)
	return out, err
}
func (s *ConversationStore) SaveSummary(ctx context.Context, claim agentpersistence.ConversationClaim, summary agentsdk.ConversationSummary) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		old, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		v := old
		c, err := s.get(ctx, tx, claim.Run.ConversationID, claim.Authority)
		if err != nil {
			return err
		}
		if claim.Run.BackgroundTask == nil && c.ActiveRunID != claim.Run.ID || c.SummaryID != summary.PreviousID || summary.ConversationID != c.ID || summary.FromSeq <= 0 || summary.FromSeq > summary.ThroughSeq || summary.Messages < 1 || summary.ThroughSeq >= claim.Run.UserSeq || summary.BeforeBytes < 1 || summary.AfterBytes < 1 || !summary.Rebuild && summary.AfterBytes >= summary.BeforeBytes {
			return conversationError("conflict", "summary_stale")
		}
		if summary.PreviousID != "" {
			q, args, e := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns("seq").Where(query.And(conversationItemScope(claim.Authority, c.ID, conversationItemSummary), query.Equal("reference_id", summary.PreviousID))).Build()
			if e != nil {
				return e
			}
			var through int64
			if e = tx.QueryRowContext(ctx, q, args...).Scan(&through); e != nil {
				return e
			}
			if summary.ThroughSeq <= through && !summary.Rebuild {
				return conversationError("conflict", "summary_stale")
			}
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(query.And(conversationItemScope(claim.Authority, c.ID, conversationItemMessage), query.Equal("seq", summary.ThroughSeq))).Build()
		if err != nil {
			return err
		}
		record, readErr := scanConversationMessageRecord(tx.QueryRowContext(ctx, q, args...))
		if readErr != nil {
			return readErr
		}
		boundary := record.message
		if boundary.Role != "assistant" {
			return conversationError("bad_request", "summary_boundary_invalid")
		}
		q, args, err = query.NewInsertBuilder(s.store.Renderer(), conversationItemTable).Columns("owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "payload_json").Values(conversationOwner(claim.Authority), c.ID, conversationItemSummary, summary.ID, summary.ID, claim.Run.ID, summary.ThroughSeq, conversationJSONParam(summary)).Build()
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return err
		}
		c.SummaryID = summary.ID
		if err = s.save(ctx, tx, c, c.Revision, claim.Authority); err != nil {
			return err
		}
		kind := agentsdk.ConversationCompactionKindHistorySummary
		if summary.Rebuild {
			kind = agentsdk.ConversationCompactionKindHistoryRebuild
		}
		if err = s.event(ctx, tx, &v, "context.compacted", map[string]any{
			"attempt": claim.Run.Attempt, "kind": kind, "summary_id": summary.ID,
			"from_seq": summary.FromSeq, "through_seq": summary.ThroughSeq, "messages": summary.Messages,
			"before_bytes": summary.BeforeBytes, "after_bytes": summary.AfterBytes, "rebuild": summary.Rebuild,
		}); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, v, old)
	})
}
func (s *ConversationStore) Memories(ctx context.Context, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	return s.memories(ctx, s.store.Database(), a)
}

// Memory is the Enterprise Memory owner's point-read boundary for update/CAS
// preparation. It reads the physical projection and verifies it against the
// immutable value snapshot without loading the owner's entire collection.
func (s *ConversationStore) Memory(ctx context.Context, id string, a agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error) {
	var out agentsdk.ConversationMemory
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	owner := conversationOwner(a)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_user_memories").
		Columns(conversationMemoryRecordColumns...).
		Where(query.And(query.Equal("owner_key", owner), query.Equal("memory_id", id))).
		Build()
	if err != nil {
		return out, err
	}
	record, err := scanConversationMemoryRecord(s.store.Database().QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return out, conversationError("not_found", "memory_not_found")
	}
	if err != nil {
		return out, err
	}
	if record.ownerKey != owner || record.memoryID != id {
		return out, conversationError("conflict", "memory_projection_drift")
	}
	return record.memory()
}
func (s *ConversationStore) memories(ctx context.Context, db conversationDB, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error) {
	owner := conversationOwner(a)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...).Where(query.Equal("owner_key", owner)).OrderBy(query.Ascending("memory_id")).Limit(257).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := []agentsdk.ConversationMemory{}
	for rows.Next() {
		record, scanErr := scanConversationMemoryRecord(rows)
		if scanErr != nil {
			return nil, errors.Join(scanErr, rows.Close())
		}
		if record.ownerKey != owner {
			return nil, errorsJoinClose(conversationError("conflict", "memory_projection_drift"), rows)
		}
		memory, decodeErr := record.memory()
		if decodeErr != nil {
			return nil, errorsJoinClose(decodeErr, rows)
		}
		out = append(out, memory)
	}
	if err = rows.Err(); err != nil {
		return nil, errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

// RecallMemories is the hot Personal Provider read. Mutable eligibility and
// partition facts are filtered by physical columns; payload_json is decoded
// only for selected values and cross-checked against the projection.
func (s *ConversationStore) RecallMemories(ctx context.Context, input enterprisememory.PersonalRecallQuery, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error) {
	return s.recallMemories(ctx, s.store.Database(), input, a)
}

func (s *ConversationStore) recallMemories(ctx context.Context, database conversationDB, input enterprisememory.PersonalRecallQuery, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	if input.ObservedAt.IsZero() || len(input.ProjectID) > 96 || len(input.ConversationID) > 96 || len(input.TaskID) > 96 || input.ProjectOnly && input.ProjectID == "" {
		return nil, conversationError("bad_request", "memory_recall_invalid")
	}
	observedAt := input.ObservedAt.UTC().UnixMilli()
	predicate := query.And(
		query.Equal("owner_key", conversationOwner(a)), query.Equal("enabled", true), query.Equal("status", agentsdk.AgentMemoryStatusActive),
		query.Equal("do_not_mention", false),
		query.Or(query.Equal("valid_from", 0), query.LessThanOrEqual("valid_from", observedAt)),
		query.Or(query.Equal("valid_until", 0), query.GreaterThanOrEqual("valid_until", observedAt)),
	)
	partitions := []query.Predicate{}
	if !input.ProjectOnly {
		partitions = append(partitions, query.And(query.Equal("scope_kind", agentsdk.ConversationMemoryScopeTenant), query.Equal("scope_key", "")))
	}
	if input.ProjectID != "" {
		partitions = append(partitions, query.And(query.Equal("scope_kind", agentsdk.ConversationMemoryScopeProject), query.Equal("scope_key", input.ProjectID)))
	}
	if !input.ProjectOnly && input.ConversationID != "" {
		partitions = append(partitions, query.And(query.Equal("scope_kind", agentsdk.ConversationMemoryScopeConversation), query.Equal("scope_key", input.ConversationID)))
	}
	if !input.ProjectOnly && input.TaskID != "" {
		partitions = append(partitions, query.And(query.Equal("scope_kind", agentsdk.ConversationMemoryScopeTask), query.Equal("scope_key", input.TaskID)))
	}
	if len(partitions) == 0 {
		return []agentsdk.ConversationMemory{}, nil
	}
	predicate = query.And(predicate, query.Or(partitions...))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_user_memories").
		Columns(conversationMemoryRecordColumns...).Where(predicate).
		OrderBy(query.Descending("importance"), query.Descending("updated_at"), query.Ascending("memory_id")).
		Limit(agentsdk.AgentMemoryMaxRankItems).Build()
	if err != nil {
		return nil, err
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	out := make([]agentsdk.ConversationMemory, 0, agentsdk.AgentMemoryMaxRankItems)
	for rows.Next() {
		record, scanErr := scanConversationMemoryRecord(rows)
		if scanErr != nil {
			return nil, errors.Join(scanErr, rows.Close())
		}
		memory, decodeErr := record.memory()
		if decodeErr != nil {
			return nil, errors.Join(decodeErr, rows.Close())
		}
		out = append(out, memory)
	}
	if err = rows.Err(); err != nil {
		return nil, errors.Join(err, rows.Close())
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeStoredConversationMemory(memory agentsdk.ConversationMemory) agentsdk.ConversationMemory {
	if memory.Kind == "" {
		memory.Kind = agentsdk.ConversationMemoryKindUserPreference
	}
	if memory.Scope.Kind == "" {
		memory.Scope.Kind = agentsdk.ConversationMemoryScopeTenant
	}
	if memory.AppliesTo == nil {
		memory.AppliesTo = []string{}
	}
	if memory.Status == "" {
		memory.Status = agentsdk.AgentMemoryStatusActive
	}
	return memory
}

func storedMemoryInput(memory agentsdk.ConversationMemory) any {
	source := cloneStoredMemorySource(memory.Source)
	if source != nil {
		source.CapturedAt = time.Time{}
	}
	return struct {
		Kind           string                                 `json:"kind"`
		Title          string                                 `json:"title"`
		Content        string                                 `json:"content"`
		Enabled        bool                                   `json:"enabled"`
		Status         string                                 `json:"status"`
		DoNotMention   bool                                   `json:"do_not_mention,omitempty"`
		Scope          agentsdk.ConversationMemoryScope       `json:"scope"`
		AppliesTo      []string                               `json:"applies_to"`
		Source         *agentsdk.ConversationMemorySource     `json:"source,omitempty"`
		Correction     *agentsdk.ConversationMemoryCorrection `json:"correction,omitempty"`
		Uncertainty    string                                 `json:"uncertainty,omitempty"`
		Importance     float64                                `json:"importance,omitempty"`
		Confidence     float64                                `json:"confidence,omitempty"`
		SupersedesID   string                                 `json:"supersedes_id,omitempty"`
		ValidFrom      *time.Time                             `json:"valid_from,omitempty"`
		ValidUntil     *time.Time                             `json:"valid_until,omitempty"`
		LastVerifiedAt *time.Time                             `json:"last_verified_at,omitempty"`
	}{memory.Kind, memory.Title, memory.Content, memory.Enabled, memory.Status, memory.DoNotMention, memory.Scope, memory.AppliesTo, source, memory.Correction, memory.Uncertainty, memory.Importance, memory.Confidence, memory.SupersedesID, memory.ValidFrom, memory.ValidUntil, memory.LastVerifiedAt}
}

func storedMemoryRequestMatches(memory agentsdk.ConversationMemory, in agentsdk.ConversationMemoryWrite) bool {
	requested := agentsdk.ConversationMemory{
		Kind:           in.Kind,
		Title:          in.Title,
		Content:        in.Content,
		Enabled:        in.Enabled,
		Status:         in.Status,
		DoNotMention:   in.DoNotMention,
		Scope:          in.Scope,
		AppliesTo:      in.AppliesTo,
		Source:         cloneStoredMemorySource(in.Source),
		Uncertainty:    in.Uncertainty,
		Importance:     in.Importance,
		Confidence:     in.Confidence,
		SupersedesID:   in.SupersedesID,
		ValidFrom:      cloneStoredTime(in.ValidFrom),
		ValidUntil:     cloneStoredTime(in.ValidUntil),
		LastVerifiedAt: cloneStoredTime(in.LastVerifiedAt),
	}
	current := memory
	current.Correction = nil
	if !reflect.DeepEqual(storedMemoryInput(current), storedMemoryInput(requested)) {
		return false
	}
	reason := strings.TrimSpace(in.CorrectionReason)
	return reason == "" || memory.Correction != nil && memory.Correction.Reason == reason
}

func (s *ConversationStore) appendMemoryChange(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority, operation string, memory agentsdk.ConversationMemory) error {
	payload, err := marshalDurableJSON(memory)
	if err != nil {
		return fmt.Errorf("encode Conversation Memory change %q revision %d: %w", memory.ID, memory.Revision, err)
	}
	q, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationMemoryChangeTable).Columns("owner_key", "memory_id", "revision", "operation", "payload_json", "created_at").Values(conversationOwner(a), memory.ID, memory.Revision, operation, payload, time.Now().UTC().UnixMilli()).Build()
	return conversationExec(ctx, tx, q, args, err)
}
func (s *ConversationStore) WriteMemory(ctx context.Context, in agentsdk.ConversationMemoryWrite, a agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error) {
	var out agentsdk.ConversationMemory
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		return s.writeMemory(ctx, tx, in, a, &out, false)
	})
	return out, err
}

// WriteMemoryCandidates is the collection write boundary used by the
// Enterprise Personal Memory owner. The transaction performs one current-set
// read, one retired-ID read, one multi-row Memory insert and one multi-row
// change-journal insert regardless of whether the collection contains 1 or 8
// candidates. Pure in-memory loops only build and map the batch.
func (s *ConversationStore) WriteMemoryCandidates(ctx context.Context, inputs []agentsdk.ConversationMemoryWrite, a agentsdk.ConversationAuthority) (out []agentsdk.ConversationMemory, returnErr error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	if len(inputs) == 0 || len(inputs) > 8 {
		return nil, conversationError("bad_request", "memory_candidate_batch_invalid")
	}
	owned := append([]agentsdk.ConversationMemoryWrite(nil), inputs...)
	seen := make(map[string]struct{}, len(owned))
	for index := range owned {
		in := &owned[index]
		if in.Kind == "" {
			in.Kind = agentsdk.ConversationMemoryKindUserPreference
		}
		if in.Scope.Kind == "" {
			in.Scope.Kind = agentsdk.ConversationMemoryScopeTenant
		}
		if in.Status == "" {
			in.Status = agentsdk.AgentMemoryStatusActive
		}
		in.AppliesTo = normalizeStoredMemoryTopics(in.AppliesTo)
		if in.ID == "" || in.ExpectedRevision != 0 || in.CorrectionReason != "" || in.Status == agentsdk.AgentMemoryStatusActive && in.SupersedesID != "" {
			return nil, conversationError("bad_request", "memory_candidate_batch_invalid")
		}
		if _, duplicate := seen[in.ID]; duplicate {
			return nil, conversationError("bad_request", "memory_candidate_batch_duplicate")
		}
		seen[in.ID] = struct{}{}
	}
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, fmt.Errorf("begin Conversation Memory candidate batch: %w", err)
	}
	defer rollbackSQLTransaction(tx, "Conversation Memory candidate batch", &returnErr)
	existing, err := s.memories(ctx, tx, a)
	if err != nil {
		return nil, fmt.Errorf("load current Conversation Memory candidate set: %w", err)
	}
	existingByID := make(map[string]agentsdk.ConversationMemory, len(existing))
	for _, memory := range existing {
		existingByID[memory.ID] = memory
	}
	ids := make([]any, 0, len(owned))
	for _, in := range owned {
		if _, found := existingByID[in.ID]; !found {
			ids = append(ids, in.ID)
		}
	}
	retired := make(map[string]struct{}, len(ids))
	if len(ids) != 0 {
		statement, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), conversationMemoryChangeTable).
			Columns("memory_id").Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.In("memory_id", ids...))).GroupBy(query.Column("memory_id")).Build()
		if buildErr != nil {
			return nil, fmt.Errorf("build retired Conversation Memory candidate query: %w", buildErr)
		}
		rows, readErr := tx.QueryContext(ctx, statement, args...)
		if readErr != nil {
			return nil, fmt.Errorf("query retired Conversation Memory candidate IDs: %w", readErr)
		}
		for rows.Next() {
			var id string
			if readErr = rows.Scan(&id); readErr != nil {
				return nil, errorsJoinClose(fmt.Errorf("scan retired Conversation Memory candidate ID: %w", readErr), rows)
			}
			retired[id] = struct{}{}
		}
		if readErr = rows.Err(); readErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("iterate retired Conversation Memory candidate IDs: %w", readErr), rows)
		}
		if readErr = rows.Close(); readErr != nil {
			return nil, fmt.Errorf("close retired Conversation Memory candidate rows: %w", readErr)
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	owner := conversationOwner(a)
	out = make([]agentsdk.ConversationMemory, len(owned))
	created := make([]agentsdk.ConversationMemory, 0, len(owned))
	for index, in := range owned {
		if current, found := existingByID[in.ID]; found {
			if !storedMemoryRequestMatches(current, in) {
				return nil, conversationError("conflict", "revision_conflict")
			}
			out[index] = current
			continue
		}
		if _, reused := retired[in.ID]; reused {
			return nil, conversationError("conflict", "memory_id_reused")
		}
		memory := agentsdk.ConversationMemory{
			ID: in.ID, Kind: in.Kind, Title: in.Title, Content: in.Content, Enabled: in.Enabled, Status: in.Status,
			DoNotMention: in.DoNotMention, Scope: in.Scope, AppliesTo: append([]string(nil), in.AppliesTo...),
			Source: cloneStoredMemorySource(in.Source), Uncertainty: in.Uncertainty, Importance: in.Importance,
			Confidence: in.Confidence, SupersedesID: in.SupersedesID, ValidFrom: cloneStoredTime(in.ValidFrom),
			ValidUntil: cloneStoredTime(in.ValidUntil), LastVerifiedAt: cloneStoredTime(in.LastVerifiedAt),
			Revision: 1, CreatedAt: now, UpdatedAt: now,
		}
		out[index] = memory
		created = append(created, memory)
	}
	if len(existing)+len(created) > 256 {
		return nil, conversationError("conflict", "memory_limit")
	}
	if len(created) == 0 {
		if err = tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit replayed Conversation Memory candidate batch: %w", err)
		}
		return out, nil
	}
	memoryInsert := query.NewInsertBuilder(s.store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...)
	changeInsert := query.NewInsertBuilder(s.store.Renderer(), conversationMemoryChangeTable).
		Columns("owner_key", "memory_id", "revision", "operation", "payload_json", "created_at")
	for _, memory := range created {
		projection, projectionErr := newConversationMemoryRecord(owner, memory)
		if projectionErr != nil {
			return nil, fmt.Errorf("project Conversation Memory candidate %q: %w", memory.ID, projectionErr)
		}
		payload, payloadErr := marshalDurableJSON(memory)
		if payloadErr != nil {
			return nil, fmt.Errorf("encode Conversation Memory change %q revision %d: %w", memory.ID, memory.Revision, payloadErr)
		}
		memoryInsert.Values(projection.values()...)
		changeInsert.Values(owner, memory.ID, memory.Revision, "create", payload, now.UnixMilli())
	}
	statement, args, err := memoryInsert.Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Memory candidate insert: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("insert Conversation Memory candidate batch: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return nil, errors.Join(conversationError("conflict", "memory_candidate_batch_conflict"), fmt.Errorf("read Conversation Memory candidate insert count: %w", err))
	}
	if rowsAffected != int64(len(created)) {
		return nil, fmt.Errorf("Conversation Memory candidate insert affected %d rows, want %d: %w", rowsAffected, len(created), conversationError("conflict", "memory_candidate_batch_conflict"))
	}
	statement, args, err = changeInsert.Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Memory candidate journal insert: %w", err)
	}
	result, err = tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("insert Conversation Memory candidate journal batch: %w", err)
	}
	rowsAffected, err = result.RowsAffected()
	if err != nil {
		return nil, errors.Join(conversationError("conflict", "memory_candidate_batch_conflict"), fmt.Errorf("read Conversation Memory candidate journal insert count: %w", err))
	}
	if rowsAffected != int64(len(created)) {
		return nil, fmt.Errorf("Conversation Memory candidate journal insert affected %d rows, want %d: %w", rowsAffected, len(created), conversationError("conflict", "memory_candidate_batch_conflict"))
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit Conversation Memory candidate batch: %w", err)
	}
	return out, nil
}

var _ enterprisememory.CandidateBatchWriter = (*ConversationStore)(nil)

func (s *ConversationStore) writeMemory(ctx context.Context, tx *sql.Tx, in agentsdk.ConversationMemoryWrite, a agentsdk.ConversationAuthority, out *agentsdk.ConversationMemory, strictRevision bool) error {
	if in.Kind == "" {
		in.Kind = agentsdk.ConversationMemoryKindUserPreference
	}
	if in.Scope.Kind == "" {
		in.Scope.Kind = agentsdk.ConversationMemoryScopeTenant
	}
	if in.Status == "" {
		in.Status = agentsdk.AgentMemoryStatusActive
	}
	if in.SupersedesID == in.ID {
		return conversationError("bad_request", "memory_invalid")
	}
	in.AppliesTo = normalizeStoredMemoryTopics(in.AppliesTo)
	owner := conversationOwner(a)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...).Where(query.And(query.Equal("owner_key", owner), query.Equal("memory_id", in.ID))).Build()
	if err != nil {
		return err
	}
	var old agentsdk.ConversationMemory
	record, err := scanConversationMemoryRecord(tx.QueryRowContext(ctx, q, args...))
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if exists {
		if record.ownerKey != owner {
			return conversationError("conflict", "memory_projection_drift")
		}
		if old, err = record.memory(); err != nil {
			return err
		}
		if old.Revision != in.ExpectedRevision {
			if !strictRevision && storedMemoryRequestMatches(old, in) {
				*out = old
				return nil
			}
			return conversationError("conflict", "revision_conflict")
		}
		if storedMemoryRequestMatches(old, in) {
			*out = old
			return nil
		}
	} else {
		if in.ExpectedRevision != 0 {
			return conversationError("conflict", "revision_conflict")
		}
		items, err := s.memories(ctx, tx, a)
		if err != nil {
			return err
		}
		if len(items) >= 256 {
			return conversationError("conflict", "memory_limit")
		}
		lookup, lookupArgs, lookupErr := query.NewSelectBuilder(s.store.Renderer(), conversationMemoryChangeTable).Projections(query.Project(query.CountAll())).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("memory_id", in.ID))).Build()
		if lookupErr != nil {
			return lookupErr
		}
		var changes int64
		if lookupErr = tx.QueryRowContext(ctx, lookup, lookupArgs...).Scan(&changes); lookupErr != nil {
			return lookupErr
		}
		if changes != 0 {
			return conversationError("conflict", "memory_id_reused")
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	correction := old.Correction
	if strings.TrimSpace(in.CorrectionReason) != "" {
		correction = &agentsdk.ConversationMemoryCorrection{PreviousRevision: old.Revision, Reason: strings.TrimSpace(in.CorrectionReason)}
	}
	*out = agentsdk.ConversationMemory{ID: in.ID, Kind: in.Kind, Title: in.Title, Content: in.Content, Enabled: in.Enabled, Status: in.Status, DoNotMention: in.DoNotMention, Scope: in.Scope, AppliesTo: in.AppliesTo, Source: cloneStoredMemorySource(in.Source), Correction: correction, Uncertainty: in.Uncertainty, Importance: in.Importance, Confidence: in.Confidence, SupersedesID: in.SupersedesID, ValidFrom: cloneStoredTime(in.ValidFrom), ValidUntil: cloneStoredTime(in.ValidUntil), LastVerifiedAt: cloneStoredTime(in.LastVerifiedAt), Revision: old.Revision + 1, CreatedAt: old.CreatedAt, UpdatedAt: now}
	if exists && reflect.DeepEqual(storedMemoryInput(old), storedMemoryInput(*out)) {
		*out = old
		return nil
	}
	if !exists {
		out.CreatedAt = now
		projection, err := newConversationMemoryRecord(owner, *out)
		if err != nil {
			return err
		}
		q, args, err = query.NewInsertBuilder(s.store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...).Values(projection.values()...).Build()
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return err
		}
		if err = s.appendMemoryChange(ctx, tx, a, "create", *out); err != nil {
			return err
		}
		return s.supersedeMemory(ctx, tx, a, *out)
	}
	projection, err := newConversationMemoryRecord(owner, *out)
	if err != nil {
		return err
	}
	q, args, err = projection.apply(query.NewUpdateBuilder(s.store.Renderer(), "_agent_user_memories")).Where(query.And(query.Equal("owner_key", owner), query.Equal("memory_id", in.ID), query.Equal("revision", in.ExpectedRevision))).Build()
	if err = conversationCAS(ctx, tx, q, args, err); err != nil {
		return err
	}
	if err = s.appendMemoryChange(ctx, tx, a, "update", *out); err != nil {
		return err
	}
	return s.supersedeMemory(ctx, tx, a, *out)
}

func (s *ConversationStore) supersedeMemory(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority, replacement agentsdk.ConversationMemory) error {
	if replacement.Status != agentsdk.AgentMemoryStatusActive || replacement.SupersedesID == "" {
		return nil
	}
	owner := conversationOwner(a)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...).Where(query.And(query.Equal("owner_key", owner), query.Equal("memory_id", replacement.SupersedesID))).Build()
	if err != nil {
		return err
	}
	record, err := scanConversationMemoryRecord(tx.QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return conversationError("conflict", "memory_supersedes_not_found")
	} else if err != nil {
		return err
	}
	if record.ownerKey != owner {
		return conversationError("conflict", "memory_projection_drift")
	}
	previous, err := record.memory()
	if err != nil {
		return err
	}
	if previous.Status == agentsdk.AgentMemoryStatusSuperseded {
		return nil
	}
	priorRevision := previous.Revision
	previous.Status, previous.Enabled = agentsdk.AgentMemoryStatusSuperseded, false
	previous.UpdatedAt, previous.Revision = time.Now().UTC().Truncate(time.Millisecond), priorRevision+1
	projection, err := newConversationMemoryRecord(owner, previous)
	if err != nil {
		return err
	}
	q, args, err = projection.apply(query.NewUpdateBuilder(s.store.Renderer(), "_agent_user_memories")).Where(query.And(query.Equal("owner_key", owner), query.Equal("memory_id", previous.ID), query.Equal("revision", priorRevision))).Build()
	if err = conversationCAS(ctx, tx, q, args, err); err != nil {
		return err
	}
	return s.appendMemoryChange(ctx, tx, a, "supersede", previous)
}

func normalizeStoredMemoryTopics(values []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value != "" && !seen[key] {
			seen[key] = true
			out = append(out, value)
		}
	}
	return out
}

func cloneStoredMemorySource(source *agentsdk.ConversationMemorySource) *agentsdk.ConversationMemorySource {
	if source == nil {
		return nil
	}
	out := *source
	return &out
}

func cloneStoredTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	out := value.UTC()
	return &out
}

func (s *ConversationStore) deleteMemory(ctx context.Context, tx *sql.Tx, id string, revision int64, a agentsdk.ConversationAuthority) error {
	owner := conversationOwner(a)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...).Where(query.And(query.Equal("owner_key", owner), query.Equal("memory_id", id), query.Equal("revision", revision))).Build()
	if err != nil {
		return err
	}
	record, err := scanConversationMemoryRecord(tx.QueryRowContext(ctx, q, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return conversationError("conflict", "revision_conflict")
		}
		return err
	}
	if record.ownerKey != owner {
		return conversationError("conflict", "memory_projection_drift")
	}
	deleted, err := record.memory()
	if err != nil {
		return err
	}
	deleted.Revision++
	deleted.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	if err = s.appendMemoryChange(ctx, tx, a, "delete", deleted); err != nil {
		return err
	}
	q, args, err = query.NewDeleteBuilder(s.store.Renderer(), "_agent_user_memories").Where(query.And(query.Equal("owner_key", owner), query.Equal("memory_id", id), query.Equal("revision", revision))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

func (s *ConversationStore) DeleteMemory(ctx context.Context, id string, revision int64, a agentsdk.ConversationAuthority) error {
	if err := conversationAuthority(a); err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error { return s.deleteMemory(ctx, tx, id, revision, a) })
}
