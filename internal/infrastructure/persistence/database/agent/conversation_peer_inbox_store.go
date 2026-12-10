package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

func (s *ConversationStore) ConversationPeerInbox(ctx context.Context, conversationID string, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationAgentMessage, error) {
	if _, err := s.Get(ctx, conversationID, a); err != nil {
		return nil, err
	}
	out := []agentsdk.ConversationAgentMessage{}
	reader := newPeerInboxBatchReader(s)
	var cursor peerInboxCursor
	for len(out) < 8 {
		batch, next, exhausted, err := reader.Read(ctx, s.store.Database(), conversationID, a, cursor)
		if err != nil {
			return nil, err
		}
		for _, candidate := range batch.candidates {
			ready, readyErr := batch.Ready(candidate.message, a)
			if readyErr != nil {
				return nil, readyErr
			}
			if ready {
				out = append(out, candidate.message)
				if len(out) == 8 {
					break
				}
			}
		}
		if exhausted {
			break
		}
		cursor = next
	}
	return out, nil
}

// Consumption is committed with the frozen model input, so a crash cannot
// lose a message between marking it read and making it recoverable by the run.
func (s *ConversationStore) consumeConversationPeerInbox(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim, ids []string, step int) error {
	reader := newPeerInboxBatchReader(s)
	consumption, err := reader.PrepareConsumption(ctx, tx, claim, ids, step)
	if err != nil {
		return err
	}
	return consumption.Commit(ctx, tx, s)
}

func (s *ConversationStore) LaunchConversationPeerMessage(ctx context.Context, runtimeID string) (agentsdk.ConversationRun, bool, error) {
	return agentsdk.ConversationRun{}, false, conversationError("unavailable", "peer_harness_admission_required")
}

func (s *ConversationStore) LaunchConversationPeerMessageWithLifecycle(ctx context.Context, runtimeID string, lifecycle *agentsdk.ConversationLifecycleManifest) (agentsdk.ConversationRun, bool, error) {
	return agentsdk.ConversationRun{}, false, conversationError("unavailable", "peer_harness_admission_required")
}

func (s *ConversationStore) LaunchConversationPeerMessageWithHarness(ctx context.Context, runtimeID string, lifecycle *agentsdk.ConversationLifecycleManifest, decider enterpriseconversation.PeerRunAdmissionDecider) (agentsdk.ConversationRun, bool, error) {
	if decider == nil {
		return agentsdk.ConversationRun{}, false, conversationError("bad_request", "peer_run_compiler_required")
	}
	return s.launchConversationPeerMessage(ctx, runtimeID, lifecycle, decider)
}

func (s *ConversationStore) launchConversationPeerMessage(ctx context.Context, runtimeID string, lifecycle *agentsdk.ConversationLifecycleManifest, decider enterpriseconversation.PeerRunAdmissionDecider) (agentsdk.ConversationRun, bool, error) {
	var out agentsdk.ConversationRun
	if decider == nil {
		return out, false, conversationError("bad_request", "peer_run_compiler_required")
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationAgentMessageTable).Columns("message_id").Where(query.And(query.Equal("runtime_id", runtimeID), query.Equal("delivery_status", peerMessageDeliveryPending))).Limit(1).Build()
	if err != nil {
		return out, false, err
	}
	var queued string
	if err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&queued); errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	} else if err != nil {
		return out, false, err
	}
	reader := newPeerLaunchBatchReader(s)
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		var cursor peerLaunchCursor
		for {
			batch, next, exhausted, readErr := reader.Read(ctx, tx, runtimeID, cursor)
			if readErr != nil {
				return readErr
			}
			for _, candidate := range batch.candidates {
				resolved, eligible, resolveErr := batch.Resolve(candidate, runtimeID)
				if resolveErr != nil {
					return resolveErr
				}
				if !eligible {
					continue
				}
				a, message, d, c := resolved.authority, resolved.message, resolved.delegation, resolved.conversation
				if err = s.checkConversationQueueCapacity(ctx, tx, a); err != nil {
					return err
				}
				now := time.Now().UTC().Truncate(time.Millisecond)
				executionTask, remaining := resolved.task, resolved.remaining
				plan, planErr := decider.DecidePeerRunAdmission(ctx, enterpriseconversation.PeerRunAdmissionRequest{
					Delegation: d, Peer: message, Conversation: c, Authority: a, Agent: resolved.agent, Lifecycle: lifecycle,
					Task: executionTask, RemainingBudget: remaining, ObservedAt: now,
				})
				if planErr != nil {
					return planErr
				}
				if plan.Run.ID != resolved.expectedRunID || plan.Run.ConversationID != c.ID || plan.Message.RunID != plan.Run.ID || plan.Message.ConversationID != c.ID ||
					plan.Conversation.ID != c.ID || plan.Conversation.Revision != c.Revision || plan.Conversation.LastSeq != plan.Message.Seq ||
					plan.Envelope.Validate() != nil || plan.Envelope.ID() != harness.RunID(plan.Run.ID) || plan.Envelope.Mode() != harness.RunModeDelegated || plan.Envelope.Input().Contract() != "enterprise.conversation.run-input" {
					return conversationError("conflict", "peer_run_plan_invalid")
				}
				if executionTask == nil {
					if plan.Task != nil || plan.Conversation.ActiveRunID != plan.Run.ID || plan.Delegation.Revision != d.Revision {
						return conversationError("conflict", "peer_run_plan_invalid")
					}
				} else {
					if plan.Task == nil || plan.Task.ID != executionTask.ID || plan.Task.Status != agentsdk.ConversationTaskStatusRunning || plan.Task.ExecutionRunID != plan.Run.ID || plan.PreviousTaskStatus != executionTask.Status ||
						plan.Run.BackgroundTask == nil || plan.Run.BackgroundTask.TaskID != executionTask.ID || plan.Conversation.ActiveRunID != "" || plan.PreviousDelegationRevision != d.Revision || plan.Delegation.Revision != d.Revision+1 || plan.Delegation.Status != "running" {
						return conversationError("conflict", "peer_task_run_plan_invalid")
					}
					q, args, err = setConversationTaskPhysical(query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable), *plan.Task).Set("updated_at", plan.Task.UpdatedAt.UnixMilli()).Set("payload_json", conversationTaskPayloadParam(*plan.Task)).Where(query.And(conversationTaskPredicate(conversationOwner(a), plan.Task.ID), query.Equal("status", plan.PreviousTaskStatus))).Build()
					if err = conversationCAS(ctx, tx, q, args, err); err != nil {
						return err
					}
					if err = s.saveConversationDelegation(ctx, tx, plan.Delegation, plan.PreviousDelegationRevision, a); err != nil {
						return err
					}
				}
				run := conversationRunRow{Authority: a, Run: plan.Run, HarnessEnvelope: cloneHarnessRunEnvelope(&plan.Envelope), Owner: enterpriseconversation.RunLeaseOwner(plan.Run.ID), Fence: 1}
				if err = captureConversationRunTrace(ctx, &run, now); err != nil {
					return err
				}
				if err = s.save(ctx, tx, plan.Conversation, c.Revision, a); err != nil {
					return err
				}
				if err = s.insertMessage(ctx, tx, plan.Message, a); err != nil {
					return err
				}
				if err = s.event(ctx, tx, &run, "run.queued", map[string]any{"message_id": plan.Message.ID, "message_seq": plan.Message.Seq, "peer_message_id": message.ID}); err != nil {
					return err
				}
				payload, payloadErr := conversationRunPayload(run)
				if payloadErr != nil {
					return payloadErr
				}
				harnessAdmission, admissionErr := newHarnessAdmissionRecord(harness.RunID(plan.Run.ID), &plan.Envelope)
				if admissionErr != nil {
					return admissionErr
				}
				if admissionErr = s.store.prepareHarnessChildAdmission(ctx, tx, agentRunKindConversation, conversationRunScopeKey(a, c.ID), conversationRunTenantKey(a), plan.Run.ID, &harnessAdmission); admissionErr != nil {
					return fmt.Errorf("admit Peer child Run: %w", admissionErr)
				}
				baseColumns := appendConversationRunExecutionProjectionColumns([]string{"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "conversation_agent_id", "request_hash", "status", "lease_owner", "fencing_token", "lease_expires_at", "event_seq"})
				baseValues := appendConversationRunExecutionProjectionValues([]any{agentRunKindConversation, conversationRunScopeKey(a, c.ID), conversationRunTenantKey(a), run.Run.ID, run.Run.ClientMessageID, conversationOwner(a), c.ID, runtimeID, a.TenantID, a.UserID, a.RoleKey, conversationRunAgentID(run.Run), run.Run.RequestHash, run.Run.Status, run.Owner, run.Fence, 0, run.EventSeq}, run.Run)
				columns := appendHarnessAdmissionColumns(baseColumns, "kernel_lease_owner", "kernel_fencing_token", "created_at", "updated_at", "payload_json")
				values := appendHarnessAdmissionValues(baseValues, harnessAdmission, run.Owner, run.Fence, run.Run.CreatedAt.UnixMilli(), run.Run.UpdatedAt.UnixMilli(), payload)
				q, args, err = query.NewInsertBuilder(s.store.Renderer(), agentRunTable).Columns(columns...).Values(values...).Build()
				if err = conversationExec(ctx, tx, q, args, err); err != nil {
					return err
				}
				if err = s.persistConversationReadyQueue(ctx, tx, conversationReadyCandidateFromRow(run), 0, run.Run.CreatedAt.UnixMilli(), run.Run.UpdatedAt.UnixMilli()); err != nil {
					return err
				}
				out = run.Run
				return nil
			}
			if exhausted {
				return nil
			}
			cursor = next
		}
	})
	return out, out.ID != "", err
}

func (s *ConversationStore) conversationDelegationRemainingBudget(ctx context.Context, tx *sql.Tx, d agentsdk.ConversationDelegation, a agentsdk.ConversationAuthority) (agentsdk.ConversationTaskBudget, error) {
	remaining := d.Budget
	var err error
	a, err = s.delegationExecutionAuthority(ctx, tx, d, a)
	if err != nil {
		return remaining, err
	}
	records, err := s.conversationAssignmentRecords(ctx, tx, d, a)
	if err != nil {
		return remaining, err
	}
	assignments, err := s.resolveAssignmentAuthorities(ctx, tx, d, records, a)
	if err != nil {
		return remaining, err
	}
	steps, err := s.assignmentUsageCount(ctx, tx, conversationRunStepTable, assignments)
	if err != nil {
		return remaining, err
	}
	tools, err := s.assignmentUsageCount(ctx, tx, conversationToolCallTable, assignments)
	if err != nil {
		return remaining, err
	}
	remaining.MaxSteps = max(0, remaining.MaxSteps-steps)
	remaining.MaxToolCalls = max(0, remaining.MaxToolCalls-tools)
	return remaining, nil
}

func (s *ConversationStore) assignmentUsageCount(ctx context.Context, db conversationDB, table string, assignments []resolvedConversationAssignment) (int, error) {
	if len(assignments) == 0 {
		return 0, nil
	}
	predicates := make([]query.Predicate, 0, len(assignments))
	requested := make(map[string]struct{}, len(assignments))
	for _, assignment := range assignments {
		key := assignmentConversationKey(assignment.authority, assignment.assignment.ConversationID)
		requested[key] = struct{}{}
		predicates = append(predicates, conversationScope(assignment.authority, assignment.assignment.ConversationID))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).
		Projections(query.Project(query.Column("owner_key")), query.Project(query.Column("conversation_id")), query.Project(query.CountAll())).
		Where(query.Or(predicates...)).GroupBy(query.Column("owner_key"), query.Column("conversation_id")).Build()
	if err != nil {
		return 0, fmt.Errorf("build assignment usage batch query for %s: %w", table, err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return 0, fmt.Errorf("read assignment usage batch from %s: %w", table, err)
	}
	total := 0
	for rows.Next() {
		var owner, conversationID string
		var count int
		if err = rows.Scan(&owner, &conversationID, &count); err != nil {
			return 0, errorsJoinClose(fmt.Errorf("scan assignment usage from %s: %w", table, err), rows)
		}
		if _, found := requested[owner+"\x00"+conversationID]; !found {
			return 0, errorsJoinClose(conversationError("forbidden", "execution_subject_mismatch"), rows)
		}
		total += count
	}
	if err = closeConversationRows(rows); err != nil {
		return 0, fmt.Errorf("finish assignment usage batch from %s: %w", table, err)
	}
	return total, nil
}

var _ persistence.ConversationPeerLifecycleRepository = (*ConversationStore)(nil)
