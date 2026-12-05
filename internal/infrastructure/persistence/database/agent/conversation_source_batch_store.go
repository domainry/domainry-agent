package agent

import (
	"context"
	"database/sql"
	"sort"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationSourceSnapshotBatchLimit = 256

type conversationSourceBatchKey struct {
	owner, conversationID, runID string
}

type conversationSourceBatchAssembly struct {
	snapshot persistence.ConversationSourceSnapshot
	edges    map[int][]agentsdk.ConversationRunReference
}

func conversationSourceReferenceKey(ref agentsdk.ConversationRunReference, authority agentsdk.ConversationAuthority) (conversationSourceBatchKey, error) {
	if err := conversationAuthority(authority); err != nil {
		return conversationSourceBatchKey{}, err
	}
	if !personalMemoryKey(ref.ConversationID) || !personalMemoryKey(ref.RunID) || ref.BeforeStep < 0 || ref.BeforeStep > 257 {
		return conversationSourceBatchKey{}, conversationError("bad_request", "source_reference_invalid")
	}
	return conversationSourceBatchKey{owner: conversationOwner(authority), conversationID: ref.ConversationID, runID: ref.RunID}, nil
}

func conversationSourceQueryKey(value dataaccess.ConversationSourceSnapshotQuery) (conversationSourceBatchKey, error) {
	return conversationSourceReferenceKey(value.Reference, value.Authority)
}

func conversationSourceBatchPredicate(keys []conversationSourceBatchKey) query.Predicate {
	items := make([]query.Predicate, 0, len(keys))
	for _, key := range keys {
		items = append(items, query.And(
			query.Equal("owner_key", key.owner),
			query.Equal("conversation_id", key.conversationID),
			query.Equal("run_id", key.runID),
		))
	}
	return query.Or(items...)
}

func (s *ConversationStore) ConversationSourceSnapshots(ctx context.Context, requests []dataaccess.ConversationSourceSnapshotQuery) ([]dataaccess.ConversationSourceSnapshotResult, error) {
	if len(requests) > conversationSourceSnapshotBatchLimit {
		return nil, conversationError("bad_request", "source_limit_exceeded")
	}
	results := make([]dataaccess.ConversationSourceSnapshotResult, len(requests))
	resultKeys := make([]conversationSourceBatchKey, len(requests))
	valid := make([]bool, len(requests))
	unique := make([]conversationSourceBatchKey, 0, len(requests))
	seen := make(map[conversationSourceBatchKey]bool, len(requests))
	for index, request := range requests {
		results[index].Query = request
		key, err := conversationSourceQueryKey(request)
		if err != nil {
			results[index].Err = err
			continue
		}
		resultKeys[index], valid[index] = key, true
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}
	if len(unique) == 0 {
		return results, nil
	}
	assemblies := make(map[conversationSourceBatchKey]*conversationSourceBatchAssembly, len(unique))
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.loadConversationSourceBatchRuns(ctx, tx, unique, assemblies); err != nil {
			return err
		}
		for _, load := range []func(context.Context, conversationDB, []conversationSourceBatchKey, map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error{
			s.loadConversationSourceBatchInputs,
			s.loadConversationSourceBatchMessages,
			s.loadConversationSourceBatchCalls,
			s.loadConversationSourceBatchPeers,
			s.loadConversationSourceBatchEdges,
		} {
			if err := load(ctx, tx, unique, assemblies); err != nil {
				return err
			}
		}
		return finalizeConversationSourceBatch(assemblies)
	})
	if err != nil {
		return nil, err
	}
	for index := range results {
		if !valid[index] {
			continue
		}
		assembly := assemblies[resultKeys[index]]
		if assembly == nil {
			results[index].Err = conversationError("not_found", "run_not_found")
			continue
		}
		results[index].Snapshot = conversationSourceSnapshotAt(assembly.snapshot, requests[index].Reference.BeforeStep)
	}
	return results, nil
}

func (s *ConversationStore) loadConversationSourceBatchRuns(ctx context.Context, db conversationDB, keys []conversationSourceBatchKey, out map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), conversationSourceBatchPredicate(keys))).Build()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		row, scanErr := scanConversationRun(rows)
		if scanErr != nil {
			return errorsJoinClose(scanErr, rows)
		}
		key := conversationSourceBatchKey{owner: conversationOwner(row.Authority), conversationID: row.Run.ConversationID, runID: row.Run.ID}
		if out[key] != nil {
			return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		out[key] = &conversationSourceBatchAssembly{snapshot: persistence.ConversationSourceSnapshot{Run: row.Run, Authority: row.Authority}, edges: map[int][]agentsdk.ConversationRunReference{}}
	}
	return errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) loadConversationSourceBatchInputs(ctx context.Context, db conversationDB, keys []conversationSourceBatchKey, out map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationStepInputTable).
		Columns("owner_key", "conversation_id", "run_id", "step_no", "source_context_json").
		Where(conversationSourceBatchPredicate(keys)).
		OrderBy(query.Ascending("owner_key"), query.Ascending("conversation_id"), query.Ascending("run_id"), query.Ascending("step_no")).Build()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key conversationSourceBatchKey
		var number int
		var raw []byte
		if err = rows.Scan(&key.owner, &key.conversationID, &key.runID, &number, &raw); err != nil {
			return errorsJoinClose(err, rows)
		}
		assembly := out[key]
		if assembly == nil {
			return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		if number == -1 {
			if assembly.snapshot.Input != nil {
				return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
			}
			value := &agentsdk.ConversationModelRequest{}
			if err = unmarshalDurableJSON(raw, value); err != nil {
				return errorsJoinClose(err, rows)
			}
			assembly.snapshot.Input = value
			continue
		}
		if number < 0 || number > 255 || len(assembly.snapshot.Steps) >= 256 {
			return errorsJoinClose(conversationError("unavailable", "source_limit_exceeded"), rows)
		}
		var sourceContext executionSourceContext
		if err = unmarshalDurableJSON(raw, &sourceContext); err != nil {
			return errorsJoinClose(err, rows)
		}
		projected, projectErr := sourceContext.stepContext(number)
		if projectErr != nil {
			return errorsJoinClose(projectErr, rows)
		}
		assembly.snapshot.Steps = append(assembly.snapshot.Steps, persistence.ConversationExecutionStep{Number: number, Input: agentsdk.ConversationStepRequest{Context: projected.Context, Messages: projected.Messages}})
		if projected.Context != nil {
			assembly.snapshot.StepContexts = append(assembly.snapshot.StepContexts, projected)
		}
	}
	return errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) loadConversationSourceBatchMessages(ctx context.Context, db conversationDB, keys []conversationSourceBatchKey, out map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error {
	columns := append([]string{"owner_key"}, conversationMessageRecordColumns...)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Columns(columns...).
		Where(query.And(query.Equal("item_kind", conversationItemMessage), conversationSourceBatchPredicate(keys))).Build()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var owner string
		var record conversationMessageRecord
		destinations := append([]any{&owner}, record.scanDestinations()...)
		if err = rows.Scan(destinations...); err != nil {
			return errorsJoinClose(err, rows)
		}
		if err = record.decode(); err != nil {
			return errorsJoinClose(err, rows)
		}
		key := conversationSourceBatchKey{owner: owner, conversationID: record.message.ConversationID, runID: record.message.RunID}
		assembly := out[key]
		if assembly == nil || assembly.snapshot.Run.AssistantMessageID == "" || record.message.ID != assembly.snapshot.Run.AssistantMessageID {
			continue
		}
		if assembly.snapshot.FinalMessage != nil {
			return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		message := record.message
		assembly.snapshot.FinalMessage = &message
	}
	return errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) loadConversationSourceBatchCalls(ctx context.Context, db conversationDB, keys []conversationSourceBatchKey, out map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).
		Columns(conversationToolRecordColumns...).Where(conversationSourceBatchPredicate(keys)).
		OrderBy(query.Ascending("owner_key"), query.Ascending("conversation_id"), query.Ascending("run_id"), query.Ascending("step_no"), query.Ascending("call_key")).Build()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		physical, call, scanErr := scanConversationToolRecordWithPhysical(rows)
		if scanErr != nil {
			return errorsJoinClose(scanErr, rows)
		}
		key := conversationSourceBatchKey{owner: physical.ownerKey, conversationID: physical.conversationID, runID: physical.runID}
		assembly := out[key]
		if assembly == nil {
			return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		if len(assembly.snapshot.Calls) >= 64 {
			return errorsJoinClose(conversationError("unavailable", "source_limit_exceeded"), rows)
		}
		assembly.snapshot.Calls = append(assembly.snapshot.Calls, call)
	}
	return errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) loadConversationSourceBatchPeers(ctx context.Context, db conversationDB, keys []conversationSourceBatchKey, out map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationAgentMessageTable).
		Columns(append([]string{"owner_key", "conversation_id", "consumed_run_id"}, conversationPeerMessageColumns...)...).
		Where(conversationSourceBatchPredicateWithRunColumn(keys, "consumed_run_id")).
		OrderBy(query.Ascending("owner_key"), query.Ascending("conversation_id"), query.Ascending("consumed_run_id"), query.Ascending("created_at"), query.Ascending("message_id")).Build()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key conversationSourceBatchKey
		message, scanErr := scanConversationPeerMessage(rows, &key.owner, &key.conversationID, &key.runID)
		if scanErr != nil {
			return errorsJoinClose(scanErr, rows)
		}
		assembly := out[key]
		if assembly == nil {
			return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		if len(assembly.snapshot.Peers) >= 128 {
			return errorsJoinClose(conversationError("unavailable", "source_limit_exceeded"), rows)
		}
		if message.ConversationID != key.conversationID || message.ConsumedByRunID != key.runID {
			return errorsJoinClose(conversationError("conflict", "peer_message_projection_drift"), rows)
		}
		assembly.snapshot.Peers = append(assembly.snapshot.Peers, message)
	}
	return errorsJoinClose(rows.Err(), rows)
}

func conversationSourceBatchPredicateWithRunColumn(keys []conversationSourceBatchKey, runColumn string) query.Predicate {
	items := make([]query.Predicate, 0, len(keys))
	for _, key := range keys {
		items = append(items, query.And(
			query.Equal("owner_key", key.owner),
			query.Equal("conversation_id", key.conversationID),
			query.Equal(runColumn, key.runID),
		))
	}
	return query.Or(items...)
}

func (s *ConversationStore) loadConversationSourceBatchEdges(ctx context.Context, db conversationDB, keys []conversationSourceBatchKey, out map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationStepSourceTable).
		Columns("owner_key", "conversation_id", "run_id", "step_no", "source_no", "source_conversation_id", "source_run_id", "before_step").
		Where(conversationSourceBatchPredicate(keys)).
		OrderBy(query.Ascending("owner_key"), query.Ascending("conversation_id"), query.Ascending("run_id"), query.Ascending("step_no"), query.Ascending("source_no")).Build()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key conversationSourceBatchKey
		var number, index int
		var ref agentsdk.ConversationRunReference
		if err = rows.Scan(&key.owner, &key.conversationID, &key.runID, &number, &index, &ref.ConversationID, &ref.RunID, &ref.BeforeStep); err != nil {
			return errorsJoinClose(err, rows)
		}
		assembly := out[key]
		if assembly == nil || number < -1 || number > 255 || !personalMemoryKey(ref.ConversationID) || !personalMemoryKey(ref.RunID) || ref.BeforeStep < 0 || ref.BeforeStep > 257 {
			return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		limit := 64
		if number == -1 {
			limit = 256
		}
		if index != len(assembly.edges[number]) || index >= limit {
			return errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		assembly.edges[number] = append(assembly.edges[number], ref)
	}
	return errorsJoinClose(rows.Err(), rows)
}

func finalizeConversationSourceBatch(values map[conversationSourceBatchKey]*conversationSourceBatchAssembly) error {
	for _, value := range values {
		if roots := value.edges[-1]; len(roots) > 0 {
			if value.snapshot.Input == nil || value.snapshot.Input.Sources == nil {
				return conversationError("conflict", "source_reference_invalid")
			}
			sources := *value.snapshot.Input.Sources
			sources.Runs = append([]agentsdk.ConversationRunReference(nil), roots...)
			value.snapshot.Input.Sources = &sources
		}
		steps := make([]int, 0, len(value.edges))
		for number := range value.edges {
			if number >= 0 {
				steps = append(steps, number)
			}
		}
		sort.Ints(steps)
		for _, number := range steps {
			value.snapshot.StepSources = append(value.snapshot.StepSources, persistence.ConversationStepSources{Step: number, Sources: append([]agentsdk.ConversationRunReference(nil), value.edges[number]...)})
		}
	}
	return nil
}

func conversationSourceSnapshotAt(value persistence.ConversationSourceSnapshot, beforeStep int) persistence.ConversationSourceSnapshot {
	value.StepSources = append([]persistence.ConversationStepSources(nil), value.StepSources...)
	for index := range value.StepSources {
		value.StepSources[index].Sources = append([]agentsdk.ConversationRunReference(nil), value.StepSources[index].Sources...)
	}
	value.Calls = append([]persistence.ConversationToolExecution(nil), value.Calls...)
	value.Peers = append([]agentsdk.ConversationAgentMessage(nil), value.Peers...)
	if value.FinalMessage != nil {
		message := *value.FinalMessage
		value.FinalMessage = &message
	}
	if value.Input != nil {
		input := *value.Input
		if value.Input.Sources != nil {
			sources := *value.Input.Sources
			sources.Runs = append([]agentsdk.ConversationRunReference(nil), sources.Runs...)
			input.Sources = &sources
		}
		value.Input = &input
	}
	value.Steps = append([]persistence.ConversationExecutionStep(nil), value.Steps...)
	value.StepContexts = append([]persistence.ConversationStepContext(nil), value.StepContexts...)
	if beforeStep > 0 {
		steps := value.Steps[:0]
		for _, step := range value.Steps {
			if step.Number < beforeStep {
				steps = append(steps, step)
			}
		}
		value.Steps = steps
		contexts := value.StepContexts[:0]
		for _, step := range value.StepContexts {
			if step.Step < beforeStep {
				contexts = append(contexts, step)
			}
		}
		value.StepContexts = contexts
	}
	return value
}

var _ dataaccess.ConversationSourceSnapshotBatchReader = (*ConversationStore)(nil)

func (s *ConversationStore) ConversationSourceAuthorities(ctx context.Context, requests []dataaccess.ConversationSourceAuthorityQuery) ([]dataaccess.ConversationSourceAuthorityResult, error) {
	if len(requests) > conversationSourceSnapshotBatchLimit {
		return nil, conversationError("bad_request", "source_limit_exceeded")
	}
	results := make([]dataaccess.ConversationSourceAuthorityResult, len(requests))
	resultKeys := make([]conversationSourceBatchKey, len(requests))
	valid := make([]bool, len(requests))
	unique := make([]conversationSourceBatchKey, 0, len(requests))
	seen := make(map[conversationSourceBatchKey]bool, len(requests))
	for index, request := range requests {
		results[index].Query = request
		key, err := conversationSourceReferenceKey(request.Reference, request.Authority)
		if err != nil {
			results[index].Err = err
			continue
		}
		resultKeys[index], valid[index] = key, true
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}
	if len(unique) == 0 {
		return results, nil
	}
	columns := append([]string{}, conversationRunAuthorityColumns...)
	columns = append(columns, "conversation_id", "run_id")
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns(columns...).
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), conversationSourceBatchPredicate(unique))).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	authorities := make(map[conversationSourceBatchKey]agentsdk.ConversationAuthority, len(unique))
	for rows.Next() {
		var key conversationSourceBatchKey
		var projection conversationRunAuthorityProjection
		destinations := append(projection.destinations(), &key.conversationID, &key.runID)
		if err = rows.Scan(destinations...); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		key.owner = projection.ownerKey
		authority, authorityErr := projection.authority()
		if authorityErr != nil {
			return nil, errorsJoinClose(authorityErr, rows)
		}
		if _, duplicate := authorities[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "source_reference_invalid"), rows)
		}
		authorities[key] = authority
	}
	if err = rows.Err(); err != nil {
		return nil, errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	for index := range results {
		if !valid[index] {
			continue
		}
		authority, found := authorities[resultKeys[index]]
		if !found {
			results[index].Err = conversationError("not_found", "run_not_found")
			continue
		}
		results[index].Authority = authority
	}
	return results, nil
}

var _ dataaccess.ConversationSourceAuthorityBatchReader = (*ConversationStore)(nil)
