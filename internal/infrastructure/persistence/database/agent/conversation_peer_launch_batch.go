package agent

import (
	"context"
	"fmt"
	"sort"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-orm/query"
)

const peerLaunchBatchSize = 64

type peerLaunchCursor struct {
	createdAt int64
	id        int64
	set       bool
}

type peerLaunchCandidate struct {
	id        int64
	createdAt int64
	message   agentsdk.ConversationAgentMessage
	authority agentsdk.ConversationAuthority
	agent     *agentsdk.ConversationAgentSnapshot
}

type peerConversationKey struct {
	owner          string
	conversationID string
}

type peerTaskKey struct {
	owner  string
	taskID string
}

type peerAssignmentFact struct {
	owner  string
	seq    int64
	record conversationAssignmentRecord
}

type peerLaunchBatch struct {
	candidates  []peerLaunchCandidate
	facts       conversationAdmissionFactBatch
	activeRuns  map[peerConversationKey]int
	tasks       map[peerTaskKey]conversationTaskRow
	assignments map[string][]peerAssignmentFact
	stepUsage   map[peerConversationKey]int
	toolUsage   map[peerConversationKey]int
}

type peerLaunchResolvedCandidate struct {
	message       agentsdk.ConversationAgentMessage
	authority     agentsdk.ConversationAuthority
	agent         *agentsdk.ConversationAgentSnapshot
	delegation    agentsdk.ConversationDelegation
	conversation  agentsdk.Conversation
	task          *agentsdk.ConversationTask
	remaining     agentsdk.ConversationTaskBudget
	expectedRunID string
}

type peerLaunchBatchReader struct {
	store *ConversationStore
}

func newPeerLaunchBatchReader(store *ConversationStore) *peerLaunchBatchReader {
	return &peerLaunchBatchReader{store: store}
}

func newPeerLaunchBatch() peerLaunchBatch {
	return peerLaunchBatch{
		facts:       newConversationAdmissionFactBatch(),
		activeRuns:  map[peerConversationKey]int{},
		tasks:       map[peerTaskKey]conversationTaskRow{},
		assignments: map[string][]peerAssignmentFact{},
		stepUsage:   map[peerConversationKey]int{},
		toolUsage:   map[peerConversationKey]int{},
	}
}

// Read performs fixed-stage bulk reads for one keyset page. Resolve is pure
// in-memory work; no candidate can introduce another SQL round trip.
func (reader *peerLaunchBatchReader) Read(ctx context.Context, db conversationDB, runtimeID string, cursor peerLaunchCursor) (peerLaunchBatch, peerLaunchCursor, bool, error) {
	batch := newPeerLaunchBatch()
	if reader == nil || reader.store == nil || db == nil {
		return batch, cursor, true, conversationError("unavailable", "peer_batch_reader_required")
	}
	candidates, next, exhausted, err := reader.readCandidates(ctx, db, runtimeID, cursor)
	if err != nil {
		return batch, cursor, true, err
	}
	for _, candidate := range candidates {
		if candidate.agent == nil || candidate.agent.External == nil {
			batch.candidates = append(batch.candidates, candidate)
		}
	}
	if len(batch.candidates) == 0 {
		return batch, next, exhausted, nil
	}
	if err = reader.loadFacts(ctx, db, &batch); err != nil {
		return peerLaunchBatch{}, cursor, true, err
	}
	return batch, next, exhausted, nil
}

func (reader *peerLaunchBatchReader) readCandidates(ctx context.Context, db conversationDB, runtimeID string, cursor peerLaunchCursor) ([]peerLaunchCandidate, peerLaunchCursor, bool, error) {
	predicate := query.And(query.Equal("runtime_id", runtimeID), query.Equal("delivery_status", peerMessageDeliveryPending))
	if cursor.set {
		predicate = query.And(predicate, query.Or(
			query.GreaterThan("created_at", cursor.createdAt),
			query.And(query.Equal("created_at", cursor.createdAt), query.GreaterThan("id", cursor.id)),
		))
	}
	columns := append([]string{"id"}, conversationPeerMessageAuthorityColumns...)
	columns = append(columns, "agent_json")
	columns = append(columns, conversationPeerMessageColumns...)
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationAgentMessageTable).
		Columns(columns...).
		Where(predicate).OrderBy(query.Ascending("created_at"), query.Ascending("id")).Limit(peerLaunchBatchSize).Build()
	if err != nil {
		return nil, cursor, true, fmt.Errorf("build peer candidate keyset query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, cursor, true, fmt.Errorf("read peer candidate keyset page: %w", err)
	}
	candidates := make([]peerLaunchCandidate, 0, peerLaunchBatchSize)
	for rows.Next() {
		var candidate peerLaunchCandidate
		var projection conversationPeerMessageAuthorityProjection
		var agentRaw []byte
		leading := append([]any{&candidate.id}, projection.destinations()...)
		leading = append(leading, &agentRaw)
		candidate.message, err = scanConversationPeerMessage(rows, leading...)
		if err != nil {
			return nil, cursor, true, errorsJoinClose(fmt.Errorf("scan peer candidate: %w", err), rows)
		}
		candidate.createdAt = candidate.message.CreatedAt.UnixMilli()
		candidate.authority, err = projection.authority()
		if err != nil {
			return nil, cursor, true, errorsJoinClose(fmt.Errorf("restore peer authority for %s: %w", candidate.message.ID, err), rows)
		}
		if err = unmarshalDurableJSON(agentRaw, &candidate.agent); err != nil {
			return nil, cursor, true, errorsJoinClose(fmt.Errorf("decode peer Agent for %s: %w", candidate.message.ID, err), rows)
		}
		if candidate.message.ID == "" || candidate.message.DelegationID == "" || candidate.message.ConversationID == "" {
			return nil, cursor, true, errorsJoinClose(conversationError("conflict", "peer_candidate_identity_invalid"), rows)
		}
		candidates = append(candidates, candidate)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, cursor, true, fmt.Errorf("finish peer candidate keyset page: %w", err)
	}
	if len(candidates) == 0 {
		return candidates, cursor, true, nil
	}
	last := candidates[len(candidates)-1]
	next := peerLaunchCursor{createdAt: last.createdAt, id: last.id, set: true}
	return candidates, next, len(candidates) < peerLaunchBatchSize, nil
}

func (reader *peerLaunchBatchReader) loadFacts(ctx context.Context, db conversationDB, batch *peerLaunchBatch) error {
	delegationIDs := map[string]struct{}{}
	for _, candidate := range batch.candidates {
		delegationIDs[candidate.message.DelegationID] = struct{}{}
	}
	values := orderedAdmissionValues(delegationIDs)
	common := newConversationAdmissionFactReader(reader.store)
	if err := common.loadDelegationSubjects(ctx, db, values, &batch.facts); err != nil {
		return err
	}
	if err := common.loadDelegations(ctx, db, values, &batch.facts); err != nil {
		return err
	}

	conversationIDs := map[string]struct{}{}
	runIDs := map[string]struct{}{}
	for _, candidate := range batch.candidates {
		conversationIDs[candidate.message.ConversationID] = struct{}{}
		if candidate.message.AfterRunID != "" {
			runIDs[candidate.message.AfterRunID] = struct{}{}
		}
		expectedRunID, idErr := enterpriseconversation.PeerRunID(candidate.message.ID)
		if idErr != nil {
			return idErr
		}
		runIDs[expectedRunID] = struct{}{}
		if record, found := batch.facts.delegations[candidate.message.DelegationID]; found {
			if record.delegation.SourceRunID != "" {
				runIDs[record.delegation.SourceRunID] = struct{}{}
			}
		}
	}
	if err := common.loadConversations(ctx, db, orderedAdmissionValues(conversationIDs), &batch.facts); err != nil {
		return err
	}
	if err := common.loadRuns(ctx, db, orderedAdmissionValues(runIDs), &batch.facts); err != nil {
		return err
	}
	if err := reader.loadActiveRuns(ctx, db, orderedAdmissionValues(conversationIDs), batch); err != nil {
		return err
	}
	if err := reader.loadAssignments(ctx, db, values, batch); err != nil {
		return err
	}

	taskIDs := map[string]struct{}{}
	usageConversations := map[string]struct{}{}
	for _, record := range batch.facts.delegations {
		taskIDs[record.delegation.TaskID] = struct{}{}
	}
	for _, assignments := range batch.assignments {
		for _, assignment := range assignments {
			taskIDs[assignment.record.TaskID] = struct{}{}
			usageConversations[assignment.record.ConversationID] = struct{}{}
		}
	}
	if err := reader.loadTasks(ctx, db, orderedAdmissionValues(taskIDs), batch); err != nil {
		return err
	}
	usageValues := orderedAdmissionValues(usageConversations)
	if err := reader.loadUsage(ctx, db, conversationRunStepTable, usageValues, batch.stepUsage); err != nil {
		return err
	}
	return reader.loadUsage(ctx, db, conversationToolCallTable, usageValues, batch.toolUsage)
}

func (reader *peerLaunchBatchReader) loadActiveRuns(ctx context.Context, db conversationDB, conversationIDs []any, batch *peerLaunchBatch) error {
	if len(conversationIDs) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), agentRunTable).
		Projections(query.Project(query.Column("owner_key")), query.Project(query.Column("conversation_id")), query.Project(query.CountAll())).
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.In("conversation_id", conversationIDs...), query.In("status", "queued", "running", "waiting_user", "waiting_confirmation", "needs_reconciliation"))).
		GroupBy(query.Column("owner_key"), query.Column("conversation_id")).Build()
	if err != nil {
		return fmt.Errorf("build peer active Runs batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read peer active Runs batch: %w", err)
	}
	for rows.Next() {
		var key peerConversationKey
		var count int
		if err = rows.Scan(&key.owner, &key.conversationID, &count); err != nil {
			return errorsJoinClose(fmt.Errorf("scan peer active Run count: %w", err), rows)
		}
		batch.activeRuns[key] = count
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish peer active Runs batch: %w", err)
	}
	return nil
}

func (reader *peerLaunchBatchReader) loadAssignments(ctx context.Context, db conversationDB, delegationIDs []any, batch *peerLaunchBatch) error {
	if len(delegationIDs) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationItemTable).
		Columns("owner_key", "subject_id", "seq", "payload_json").
		Where(query.And(query.Equal("item_kind", conversationItemDelegationAssignment), query.In("subject_id", delegationIDs...))).
		OrderBy(query.Ascending("subject_id"), query.Ascending("seq")).Build()
	if err != nil {
		return fmt.Errorf("build peer assignments batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read peer assignments batch: %w", err)
	}
	for rows.Next() {
		var fact peerAssignmentFact
		var delegationID string
		var raw []byte
		if err = rows.Scan(&fact.owner, &delegationID, &fact.seq, &raw); err != nil {
			return errorsJoinClose(fmt.Errorf("scan peer assignment: %w", err), rows)
		}
		if err = unmarshalDurableJSON(raw, &fact.record); err != nil {
			return errorsJoinClose(fmt.Errorf("decode peer assignment %s/%d: %w", delegationID, fact.seq, err), rows)
		}
		if fact.record.Number != fact.seq {
			return errorsJoinClose(conversationError("conflict", "delegation_assignment_invalid"), rows)
		}
		batch.assignments[delegationID] = append(batch.assignments[delegationID], fact)
		if len(batch.assignments[delegationID]) > 16 {
			return errorsJoinClose(conversationError("conflict", "delegation_assignment_invalid"), rows)
		}
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish peer assignments batch: %w", err)
	}
	return nil
}

func (reader *peerLaunchBatchReader) loadTasks(ctx context.Context, db conversationDB, taskIDs []any, batch *peerLaunchBatch) error {
	if len(taskIDs) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationTaskTable).
		Columns(conversationTaskColumns...).Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.In("task_id", taskIDs...))).Build()
	if err != nil {
		return fmt.Errorf("build peer Tasks batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read peer Tasks batch: %w", err)
	}
	for rows.Next() {
		owner, row, scanErr := scanConversationTaskWithOwner(rows)
		if scanErr != nil {
			return errorsJoinClose(fmt.Errorf("scan peer Task: %w", scanErr), rows)
		}
		key := peerTaskKey{owner: owner, taskID: row.task.ID}
		if _, exists := batch.tasks[key]; exists || conversationOwner(row.authority) != owner {
			return errorsJoinClose(conversationError("conflict", "delegation_assignment_invalid"), rows)
		}
		batch.tasks[key] = row
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish peer Tasks batch: %w", err)
	}
	return nil
}

func (reader *peerLaunchBatchReader) loadUsage(ctx context.Context, db conversationDB, table string, conversationIDs []any, output map[peerConversationKey]int) error {
	if len(conversationIDs) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), table).
		Projections(query.Project(query.Column("owner_key")), query.Project(query.Column("conversation_id")), query.Project(query.CountAll())).
		Where(query.In("conversation_id", conversationIDs...)).GroupBy(query.Column("owner_key"), query.Column("conversation_id")).Build()
	if err != nil {
		return fmt.Errorf("build peer usage batch query for %s: %w", table, err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read peer usage batch from %s: %w", table, err)
	}
	for rows.Next() {
		var key peerConversationKey
		var count int
		if err = rows.Scan(&key.owner, &key.conversationID, &count); err != nil {
			return errorsJoinClose(fmt.Errorf("scan peer usage from %s: %w", table, err), rows)
		}
		output[key] = count
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish peer usage batch from %s: %w", table, err)
	}
	return nil
}

func (batch peerLaunchBatch) Resolve(candidate peerLaunchCandidate, runtimeID string) (peerLaunchResolvedCandidate, bool, error) {
	if candidate.authority.RuntimeID != runtimeID {
		return peerLaunchResolvedCandidate{}, false, conversationError("forbidden", "runtime_denied")
	}
	record, found := batch.facts.delegations[candidate.message.DelegationID]
	if !found {
		return peerLaunchResolvedCandidate{}, false, conversationError("not_found", "delegation_not_found")
	}
	delegation := record.delegation
	source, execution, err := batch.delegationSubjects(candidate, delegation)
	if err != nil {
		return peerLaunchResolvedCandidate{}, false, err
	}
	if record.owner != conversationOwner(source) {
		return peerLaunchResolvedCandidate{}, false, conversationError("not_found", "delegation_not_found")
	}
	delegation.OwnerUserID = source.UserID
	ready, err := batch.messageReady(candidate.message, delegation, candidate.authority)
	if err != nil || !ready {
		return peerLaunchResolvedCandidate{}, false, err
	}
	var recipient agentsdk.ConversationAuthority
	switch candidate.message.ConversationID {
	case delegation.SourceConversationID:
		recipient = source
	case delegation.ConversationID:
		recipient = execution
	default:
		return peerLaunchResolvedCandidate{}, false, conversationError("forbidden", "agent_message_recipient_invalid")
	}
	if conversationOwner(recipient) != conversationOwner(candidate.authority) {
		return peerLaunchResolvedCandidate{}, false, conversationError("forbidden", "execution_subject_mismatch")
	}
	conversationRecord, found := batch.facts.conversations[candidate.message.ConversationID]
	if !found || conversationRecord.owner != conversationOwner(recipient) {
		return peerLaunchResolvedCandidate{}, false, conversationError("not_found", "not_found")
	}
	conversation := conversationRecord.conversation
	if conversation.Archived || conversation.ActiveRunID != "" || batch.activeRuns[peerConversationKey{owner: conversationRecord.owner, conversationID: conversation.ID}] > 0 {
		return peerLaunchResolvedCandidate{}, false, nil
	}
	expectedRunID, err := enterpriseconversation.PeerRunID(candidate.message.ID)
	if err != nil {
		return peerLaunchResolvedCandidate{}, false, err
	}
	runKey := conversationAdmissionRunKey{owner: conversationRecord.owner, conversationID: conversation.ID, runID: expectedRunID}
	if _, exists := batch.facts.runs[runKey]; exists {
		return peerLaunchResolvedCandidate{}, false, nil
	}

	resolved := peerLaunchResolvedCandidate{
		message: candidate.message, authority: recipient, agent: candidate.agent, delegation: delegation,
		conversation: conversation, expectedRunID: expectedRunID,
	}
	if conversation.ID != delegation.ConversationID {
		return resolved, true, nil
	}
	switch delegation.Status {
	case "paused", "cancelled", "rejected", "accepted_delivery", "needs_update", "needs_changes":
		return peerLaunchResolvedCandidate{}, false, nil
	}
	taskRow, found := batch.tasks[peerTaskKey{owner: conversationOwner(recipient), taskID: delegation.TaskID}]
	if !found {
		return peerLaunchResolvedCandidate{}, false, conversationError("not_found", "task_not_found")
	}
	if taskRow.authority != recipient {
		return peerLaunchResolvedCandidate{}, false, conversationError("forbidden", "execution_subject_mismatch")
	}
	remaining, err := batch.remainingBudget(delegation, source)
	if err != nil {
		return peerLaunchResolvedCandidate{}, false, err
	}
	if remaining.MaxSteps < 1 || remaining.MaxToolCalls < 1 {
		return peerLaunchResolvedCandidate{}, false, nil
	}
	task := taskRow.task
	resolved.task, resolved.remaining = &task, remaining
	return resolved, true, nil
}

func (batch peerLaunchBatch) delegationSubjects(candidate peerLaunchCandidate, delegation agentsdk.ConversationDelegation) (agentsdk.ConversationAuthority, agentsdk.ConversationAuthority, error) {
	if subjects, found := batch.facts.subjects[delegation.ID]; found {
		owner := conversationOwner(candidate.authority)
		if owner != conversationOwner(subjects.source) && owner != conversationOwner(subjects.execution) {
			return agentsdk.ConversationAuthority{}, agentsdk.ConversationAuthority{}, conversationError("forbidden", "execution_subject_mismatch")
		}
		return subjects.source, subjects.execution, nil
	}
	taskRow, found := batch.tasks[peerTaskKey{owner: conversationOwner(candidate.authority), taskID: delegation.TaskID}]
	if !found || conversationAuthority(taskRow.authority) != nil || conversationOwner(taskRow.authority) != conversationOwner(candidate.authority) || taskRow.task.DelegationID != delegation.ID || taskRow.task.ExecutionConversationID != delegation.ConversationID {
		return agentsdk.ConversationAuthority{}, agentsdk.ConversationAuthority{}, conversationError("forbidden", "execution_subject_mismatch")
	}
	source, execution := taskRow.authority, taskRow.authority
	if delegation.SourceRunID != "" {
		key := conversationAdmissionRunKey{owner: conversationOwner(source), conversationID: delegation.SourceConversationID, runID: delegation.SourceRunID}
		run, found := batch.facts.runs[key]
		if !found {
			return agentsdk.ConversationAuthority{}, agentsdk.ConversationAuthority{}, conversationError("not_found", "run_not_found")
		}
		if conversationOwner(run.Authority) != conversationOwner(source) {
			return agentsdk.ConversationAuthority{}, agentsdk.ConversationAuthority{}, conversationError("forbidden", "execution_subject_mismatch")
		}
		source = run.Authority
	}
	return source, execution, nil
}

func (batch peerLaunchBatch) messageReady(message agentsdk.ConversationAgentMessage, delegation agentsdk.ConversationDelegation, authority agentsdk.ConversationAuthority) (bool, error) {
	if message.Superseded || delegation.SubjectExited {
		return false, nil
	}
	if message.ParticipantUserID != "" {
		grant, allowed := delegationParticipant(delegation, message.ParticipantUserID, "communicate")
		if !allowed || grant.Revision != message.ParticipantRevision || message.FromUserID != message.ParticipantUserID {
			return false, nil
		}
	}
	if message.BriefVersion != delegation.Brief.Version || max(1, message.AgreementRevision) != delegation.AgreementRevision || message.ConversationID != delegation.ConversationID && message.ConversationID != delegation.SourceConversationID {
		return false, nil
	}
	if message.DisagreementID != "" {
		current := false
		for _, issue := range delegation.Disagreements {
			current = current || issue.ID == message.DisagreementID && issue.Revision == message.DisagreementRevision
		}
		if !current {
			return false, nil
		}
	}
	if message.AfterRunID != "" {
		key := conversationAdmissionRunKey{owner: conversationOwner(authority), conversationID: message.ConversationID, runID: message.AfterRunID}
		run, found := batch.facts.runs[key]
		if !found {
			return false, conversationError("not_found", "run_not_found")
		}
		if !run.Run.Terminal() {
			return false, nil
		}
	}
	return true, nil
}

func (batch peerLaunchBatch) remainingBudget(delegation agentsdk.ConversationDelegation, source agentsdk.ConversationAuthority) (agentsdk.ConversationTaskBudget, error) {
	remaining := delegation.Budget
	assignments := batch.assignments[delegation.ID]
	if len(assignments) > 16 {
		return remaining, conversationError("conflict", "delegation_assignment_invalid")
	}
	sort.Slice(assignments, func(i, j int) bool { return assignments[i].seq < assignments[j].seq })
	for _, fact := range assignments {
		assignment := fact.record.ConversationDelegationAssignment
		if fact.owner != conversationOwner(source) || fact.record.ExecutionAuthority == nil || !sameConversationTenant(source, *fact.record.ExecutionAuthority) {
			return remaining, conversationError("forbidden", "execution_subject_mismatch")
		}
		executor := *fact.record.ExecutionAuthority
		taskRow, found := batch.tasks[peerTaskKey{owner: conversationOwner(executor), taskID: assignment.TaskID}]
		if !found || taskRow.authority != executor || taskRow.task.DelegationID != delegation.ID || taskRow.task.ExecutionConversationID != assignment.ConversationID || taskRow.task.Agent == nil || taskRow.task.Agent.ID != assignment.AgentID || taskRow.task.Agent.Revision != assignment.AgentRevision {
			return remaining, conversationError("conflict", "delegation_assignment_invalid")
		}
		if assignment.ExecutionSubject != nil && *assignment.ExecutionSubject != (agentsdk.ConversationExecutionSubject{RuntimeID: executor.RuntimeID, TenantID: executor.TenantID, UserID: executor.UserID}) {
			return remaining, conversationError("forbidden", "execution_subject_mismatch")
		}
		key := peerConversationKey{owner: conversationOwner(executor), conversationID: assignment.ConversationID}
		remaining.MaxSteps = max(0, remaining.MaxSteps-batch.stepUsage[key])
		remaining.MaxToolCalls = max(0, remaining.MaxToolCalls-batch.toolUsage[key])
	}
	return remaining, nil
}
