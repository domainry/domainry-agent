package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-foundation/requestcontext"
	"github.com/domainry/domainry-foundation/telemetry"
	"github.com/domainry/domainry-orm/query"
)

type conversationRunRow struct {
	HasRequirementsSnapshot  bool
	Run                      agentsdk.ConversationRun
	Authority                agentsdk.ConversationAuthority
	Owner                    string
	Fence, Expires, EventSeq int64
	TraceContext             json.RawMessage
	EligibleAt               time.Time
}

type conversationRunDurablePayload struct {
	agentsdk.ConversationRun
	TraceContext json.RawMessage `json:"_domainry_trace_context,omitempty"`
	EligibleAt   time.Time       `json:"_domainry_eligible_at,omitempty"`
}

var conversationRunColumns = []string{"payload_json", "authority_json", "request_hash", "lease_owner", "fencing_token", "lease_expires_at", "event_seq"}

func conversationRunScope(a agentsdk.ConversationAuthority, conversationID string) query.Predicate {
	return query.And(agentRunKindPredicate(agentRunKindConversation), conversationScope(a, conversationID))
}

func conversationRunScopeKey(a agentsdk.ConversationAuthority, conversationID string) string {
	return conversationHash([]string{conversationOwner(a), conversationID})
}

func conversationRunWorkspaceKey(a agentsdk.ConversationAuthority) string {
	return conversationHash([]string{a.RuntimeID, a.WorkspaceID})
}

func scanConversationRun(row interface{ Scan(...any) error }) (conversationRunRow, error) {
	var v conversationRunRow
	var raw, authority []byte
	err := row.Scan(&raw, &authority, &v.Run.RequestHash, &v.Owner, &v.Fence, &v.Expires, &v.EventSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return v, conversationError("not_found", "run_not_found")
	}
	if err != nil {
		return v, err
	}
	hash := v.Run.RequestHash
	var durable conversationRunDurablePayload
	if err = unmarshalDurableJSON(raw, &durable); err != nil {
		return v, err
	}
	v.Run = durable.ConversationRun
	v.TraceContext = append(json.RawMessage(nil), durable.TraceContext...)
	v.EligibleAt = durable.EligibleAt
	var envelope struct {
		BackgroundTask map[string]json.RawMessage `json:"background_task"`
	}
	if unmarshalDurableJSON(raw, &envelope) == nil {
		requirements := envelope.BackgroundTask["requirements"]
		v.HasRequirementsSnapshot = len(requirements) > 0 && string(requirements) != "null"
	}
	v.Run.RequestHash = hash
	v.Run.LastEventSeq = v.EventSeq
	err = unmarshalDurableJSON(authority, &v.Authority)
	return v, err
}

func conversationRunPayload(v conversationRunRow) []byte {
	return conversationJSON(conversationRunDurablePayload{
		ConversationRun: v.Run,
		TraceContext:    append(json.RawMessage(nil), v.TraceContext...),
		EligibleAt:      v.EligibleAt,
	})
}

func captureConversationRunTrace(ctx context.Context, v *conversationRunRow, eligibleAt time.Time) error {
	if v == nil {
		return conversationError("bad_request", "run_invalid")
	}
	producer := requestcontext.WithOwnerExecutionID(ctx, v.Run.ID)
	encoded, err := json.Marshal(telemetry.CaptureAsyncLink(producer))
	if err != nil {
		return err
	}
	v.TraceContext = append(json.RawMessage(nil), encoded...)
	v.EligibleAt = eligibleAt.UTC()
	return nil
}
func (s *ConversationStore) runRow(ctx context.Context, db conversationDB, id, runID string, a agentsdk.ConversationAuthority) (conversationRunRow, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.And(conversationRunScope(a, id), query.Equal("run_id", runID))).Build()
	if err != nil {
		return conversationRunRow{}, err
	}
	return scanConversationRun(db.QueryRowContext(ctx, q, args...))
}
func (s *ConversationStore) Run(ctx context.Context, id, runID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	if _, err := s.Get(ctx, id, a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	v, err := s.runRow(ctx, s.store.Database(), id, runID, a)
	if err != nil {
		return v.Run, err
	}
	err = s.projectConversationRunAudit(ctx, &v.Run, a)
	return v.Run, err
}
func (s *ConversationStore) saveRun(ctx context.Context, tx *sql.Tx, v, old conversationRunRow) error {
	if conversationOwner(v.Authority) != conversationOwner(old.Authority) {
		return conversationError("forbidden", "authority_invalid")
	}
	v.Run.UpdatedAt = time.Now().UTC()
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).Set("payload_json", conversationRunPayload(v)).Set("authority_json", conversationJSON(v.Authority)).Set("status", v.Run.Status).Set("memory_candidate_state", memoryCandidateState(v.Run.Memory)).Set("lease_owner", v.Owner).Set("fencing_token", v.Fence).Set("lease_expires_at", v.Expires).Set("event_seq", v.EventSeq).Set("updated_at", v.Run.UpdatedAt.UnixMilli()).Where(query.And(conversationRunScope(old.Authority, v.Run.ConversationID), query.Equal("run_id", v.Run.ID), query.Equal("fencing_token", old.Fence), query.Equal("status", old.Run.Status), query.Equal("event_seq", old.EventSeq))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}
func (s *ConversationStore) event(ctx context.Context, tx *sql.Tx, v *conversationRunRow, kind string, data map[string]any) error {
	if err := projectConversationExecutionEvent(&v.Run, kind, data); err != nil {
		return err
	}
	if err := s.recordGeneratedMessageEvent(ctx, tx, v, kind, data); err != nil {
		return err
	}
	v.EventSeq++
	v.Run.LastEventSeq = v.EventSeq
	v.Run.UpdatedAt = time.Now().UTC()
	e := agentsdk.ConversationEvent{RunID: v.Run.ID, Seq: v.EventSeq, Type: kind, Data: data, CreatedAt: time.Now().UTC()}
	itemKey := conversationRunEventItemKey(v.Run.ID, e.Seq)
	q, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationItemTable).Columns("owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "payload_json").Values(conversationOwner(v.Authority), v.Run.ConversationID, conversationItemRunEvent, itemKey, itemKey, v.Run.ID, e.Seq, conversationJSON(e)).Build()
	return conversationExec(ctx, tx, q, args, err)
}
func (s *ConversationStore) Enqueue(ctx context.Context, id string, in agentsdk.ConversationSend, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	var out agentsdk.ConversationRun
	if !validStoredConversationReferences(in.References) || len(in.Content) > 0 && !validStoredConversationContent("user", in.Message, in.Content, id, false) {
		return out, conversationError("bad_request", "message_content_invalid")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		c, err := s.get(ctx, tx, id, a)
		if err != nil {
			return err
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.And(conversationRunScope(a, id), query.Equal("idempotency_key", in.ClientMessageID))).Build()
		if err != nil {
			return err
		}
		previous, err := scanConversationRun(tx.QueryRowContext(ctx, q, args...))
		hash := conversationHash(in)
		if err == nil {
			if previous.Run.RequestHash != hash {
				return conversationError("conflict", "idempotency_conflict")
			}
			out = previous.Run
			return nil
		}
		var coded *agentsdk.Error
		if !errors.As(err, &coded) || coded.Code != "agent.conversation.run_not_found" {
			return err
		}
		if c.DelegationID != "" {
			return conversationError("conflict", "delegation_message_required")
		}
		if c.Archived {
			return conversationError("conflict", "archived")
		}
		if c.ActiveRunID != "" {
			return conversationError("conflict", "busy")
		}
		if err = s.checkConversationQueueCapacity(ctx, tx, a); err != nil {
			return err
		}
		now := time.Now().UTC()
		if c.AgentID != "" && (in.ExecutionAgent == nil || in.ExecutionAgent.ID != c.AgentID) {
			return conversationError("conflict", "agent_changed")
		}
		v := conversationRunRow{Authority: a, Run: agentsdk.ConversationRun{ID: conversationID("crun_"), Agent: in.ExecutionAgent, Lifecycle: in.ExecutionLifecycle, ConversationID: id, ClientMessageID: in.ClientMessageID, RequestHash: hash, Status: "queued", UserSeq: c.LastSeq + 1, CreatedAt: now, UpdatedAt: now}}
		if err = captureConversationRunTrace(ctx, &v, now); err != nil {
			return err
		}
		if in.WriteScope != nil {
			scope := *in.WriteScope
			v.Run.WriteScope = &scope
		}
		m := agentsdk.ConversationMessage{ID: conversationID("msg_"), ConversationID: id, RunID: v.Run.ID, Seq: v.Run.UserSeq, Role: "user", Content: in.Message, ContentBlocks: in.Content, References: in.References, CreatedAt: now}
		if c.TitleOrigin == agentsdk.ConversationTitleOriginUnset && c.Title == "" {
			if title := automaticConversationTitle(m); title != "" {
				c.Title = title
				c.TitleOrigin = agentsdk.ConversationTitleOriginGenerated
				c.TitleStatus = agentsdk.ConversationTitleStatusReady
			}
		}
		c.LastSeq = m.Seq
		c.ActiveRunID = v.Run.ID
		if err = s.save(ctx, tx, c, c.Revision, a); err != nil {
			return err
		}
		if err = s.insertMessage(ctx, tx, m, a); err != nil {
			return err
		}
		if err = s.event(ctx, tx, &v, "run.queued", map[string]any{"message_id": m.ID, "message_seq": m.Seq}); err != nil {
			return err
		}
		q, args, err = query.NewInsertBuilder(s.store.Renderer(), agentRunTable).Columns("run_kind", "scope_key", "workspace_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_json", "request_hash", "status", "lease_owner", "fencing_token", "lease_expires_at", "event_seq", "created_at", "updated_at", "payload_json").Values(agentRunKindConversation, conversationRunScopeKey(a, id), conversationRunWorkspaceKey(a), v.Run.ID, in.ClientMessageID, conversationOwner(a), id, a.RuntimeID, conversationJSON(a), hash, "queued", "", 0, 0, v.EventSeq, now.UnixMilli(), now.UnixMilli(), conversationRunPayload(v)).Build()
		out = v.Run
		return conversationExec(ctx, tx, q, args, err)
	})
	return out, err
}
func (s *ConversationStore) Claim(ctx context.Context, runtimeID, owner string, ttl time.Duration) (agentpersistence.ConversationClaim, bool, error) {
	var claim agentpersistence.ConversationClaim
	found := false
	if runtimeID == "" || owner == "" || ttl <= 0 {
		return claim, false, conversationError("bad_request", "claim_invalid")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		const claimPageSize = 512
		saturatedOwners := map[string]bool{}
		saturatedWorkspaces := map[string]bool{}
		for offset := 0; ; offset += claimPageSize {
			builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("runtime_id", runtimeID), query.Or(query.Equal("status", "queued"), query.And(query.Equal("status", "running"), query.LessThanOrEqual("lease_expires_at", now.UnixMilli()))))).OrderBy(query.Ascending("created_at"), query.Ascending("run_id")).Limit(claimPageSize).Offset(offset)
			profile := s.store.Profile()
			if profile != nil && profile.Capabilities().RowLock {
				var err error
				builder, err = profile.ApplyClaimLock(builder, profile.Capabilities().SkipLocked)
				if err != nil {
					return err
				}
			}
			q, args, err := builder.Build()
			if err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, q, args...)
			if err != nil {
				return err
			}
			candidates := []conversationRunRow{}
			for rows.Next() {
				candidate, scanErr := scanConversationRun(rows)
				if scanErr != nil {
					_ = rows.Close()
					return scanErr
				}
				candidates = append(candidates, candidate)
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return err
			}
			for _, old := range candidates {
				if old.Authority.RuntimeID != runtimeID {
					return conversationError("forbidden", "runtime_denied")
				}
				if old.Run.Status == "queued" {
					available, err := s.peerAgentCapacity(ctx, tx, old)
					if err != nil {
						return err
					}
					if !available {
						continue
					}
					ownerKey := conversationOwner(old.Authority)
					workspaceKey := conversationHash([]string{old.Authority.RuntimeID, old.Authority.WorkspaceID})
					if saturatedOwners[ownerKey] || saturatedWorkspaces[workspaceKey] {
						continue
					}
					if capacityErr := s.checkConversationRunningCapacity(ctx, tx, old.Authority); capacityErr != nil {
						var coded *agentsdk.Error
						if errors.As(capacityErr, &coded) && coded.Class == "rate_limited" {
							switch coded.Code {
							case "agent.conversation.user_execution_quota":
								saturatedOwners[ownerKey] = true
							case "agent.conversation.workspace_execution_quota":
								saturatedWorkspaces[workspaceKey] = true
							}
							continue
						}
						return capacityErr
					}
				}
				c, getErr := s.get(ctx, tx, old.Run.ConversationID, old.Authority)
				if getErr != nil {
					return getErr
				}
				if old.Run.BackgroundTask == nil && c.ActiveRunID != old.Run.ID {
					return conversationError("conflict", "run_superseded")
				}
				v := old
				v.Owner = owner
				v.Fence++
				v.Expires = now.Add(ttl).UnixMilli()
				v.Run.Status = "running"
				v.Run.Attempt++
				v.Run.DraftText, v.Run.DraftBytes = "", 0
				if err = s.event(ctx, tx, &v, "run.started", map[string]any{"attempt": v.Run.Attempt, "recovered": old.Run.Status == "running", "draft_reset": true}); err != nil {
					return err
				}
				if err = s.saveRun(ctx, tx, v, old); err != nil {
					return err
				}
				claim = agentpersistence.ConversationClaim{Authority: v.Authority, Run: v.Run, Owner: owner, Fence: v.Fence, ExpiresAt: time.UnixMilli(v.Expires), TraceContext: append(json.RawMessage(nil), v.TraceContext...), EligibleAt: v.EligibleAt}
				found = true
				return nil
			}
			if len(candidates) < claimPageSize {
				return nil
			}
		}
	})
	return claim, found, err
}
func (s *ConversationStore) claimed(ctx context.Context, tx *sql.Tx, claim agentpersistence.ConversationClaim) (conversationRunRow, error) {
	v, err := s.runRow(ctx, tx, claim.Run.ConversationID, claim.Run.ID, claim.Authority)
	if err != nil {
		return v, err
	}
	if v.Run.Status != "running" || v.Owner != claim.Owner || v.Fence != claim.Fence || v.Expires <= time.Now().UnixMilli() {
		return v, conversationError("conflict", "lease_lost")
	}
	if task := v.Run.BackgroundTask; task != nil && task.DelegationID != "" {
		d, err := s.conversationDelegation(ctx, tx, task.DelegationID, claim.Authority)
		if err != nil {
			return v, err
		}
		if d.TaskID != task.TaskID || d.ConversationID != v.Run.ConversationID || d.Status != "running" && d.Status != "delivered" || len(d.PendingChanges) > 0 || max(1, task.AgreementRevision) != d.AgreementRevision || task.BriefVersion != d.Brief.Version {
			return v, conversationError("conflict", "delegation_superseded")
		}
	}
	return v, nil
}
func (s *ConversationStore) Heartbeat(ctx context.Context, claim agentpersistence.ConversationClaim, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, conversationError("bad_request", "claim_invalid")
	}
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).Set("lease_expires_at", time.Now().Add(ttl).UnixMilli()).Where(query.And(conversationRunScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID), query.Equal("status", "running"), query.Equal("lease_owner", claim.Owner), query.Equal("fencing_token", claim.Fence), query.GreaterThan("lease_expires_at", time.Now().UnixMilli()))).Build()
	if err != nil {
		return false, err
	}
	result, err := s.store.Database().ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
func (s *ConversationStore) AppendEvent(ctx context.Context, claim agentpersistence.ConversationClaim, kind string, data map[string]any) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		old, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		v := old
		if err = s.event(ctx, tx, &v, kind, data); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, v, old)
	})
}

func (s *ConversationStore) AppendDelta(ctx context.Context, claim agentpersistence.ConversationClaim, offset int, delta string) error {
	if offset < 0 || delta == "" || !utf8.ValidString(delta) || strings.ContainsRune(delta, 0) {
		return conversationError("bad_request", "delta_invalid")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		old, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		size := len(old.Run.DraftText)
		if offset < size {
			if len(delta) <= size-offset && old.Run.DraftText[offset:offset+len(delta)] == delta {
				return nil
			}
			return conversationError("conflict", "delta_conflict")
		}
		if offset != size {
			return conversationError("conflict", "delta_offset_invalid")
		}
		v := old
		v.Run.DraftText += delta
		v.Run.DraftBytes = len(v.Run.DraftText)
		if err = s.event(ctx, tx, &v, "message.delta", map[string]any{"attempt": v.Run.Attempt, "offset": offset, "text": delta}); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, v, old)
	})
}
func (s *ConversationStore) Finish(ctx context.Context, claim agentpersistence.ConversationClaim, result agentsdk.ConversationModelResult, code string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		old, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		v := old
		c, err := s.get(ctx, tx, v.Run.ConversationID, v.Authority)
		if err != nil {
			return err
		}
		background := v.Run.BackgroundTask != nil
		if !background && c.ActiveRunID != v.Run.ID {
			return conversationError("conflict", "run_superseded")
		}
		v.Run.Status = "failed"
		v.Run.ErrorCode = code
		v.Run.Model = result.Model
		v.Run.Usage = result.Usage
		v.Run.Memory = result.Memory
		v.Owner = ""
		v.Expires = 0
		if code == "" {
			if old.Run.DraftBytes > 0 && old.Run.DraftText != result.Content {
				return conversationError("conflict", "draft_mismatch")
			}
			v.Run.Status = "completed"
			step := -1
			if len(v.Run.Steps) != 0 {
				step = v.Run.Steps[len(v.Run.Steps)-1].Number
			}
			generation := conversationMessageGeneration(v.Run, step)
			generation.Status = "completed"
			m, messageErr := s.generatedMessage(ctx, tx, &v, generation, result.Content)
			if messageErr != nil {
				return messageErr
			}
			c, err = s.get(ctx, tx, v.Run.ConversationID, v.Authority)
			if err != nil {
				return err
			}
			v.Run.AssistantMessageID = m.ID
			c.LastSeq = m.Seq
			v.Run.DraftText, v.Run.DraftBytes = "", 0
		}
		if !background {
			c.ActiveRunID = ""
		}
		if err = s.save(ctx, tx, c, c.Revision, v.Authority); err != nil {
			return err
		}
		if err = s.event(ctx, tx, &v, "run."+v.Run.Status, map[string]any{"attempt": v.Run.Attempt, "assistant_message_id": v.Run.AssistantMessageID, "error_code": code}); err != nil {
			return err
		}
		if err = s.finishConversationTask(ctx, tx, v.Run, v.Authority, result.Content); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, v, old)
	})
}
func (s *ConversationStore) Cancel(ctx context.Context, id, runID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	return s.transition(ctx, id, runID, a, false)
}
func (s *ConversationStore) Resume(ctx context.Context, id, runID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	return s.transition(ctx, id, runID, a, true)
}
func (s *ConversationStore) transition(ctx context.Context, id, runID string, a agentsdk.ConversationAuthority, resume bool) (agentsdk.ConversationRun, error) {
	var out agentsdk.ConversationRun
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = s.transitionRun(ctx, tx, id, runID, a, resume)
		return err
	})
	return out, err
}
func (s *ConversationStore) transitionRun(ctx context.Context, tx *sql.Tx, id, runID string, a agentsdk.ConversationAuthority, resume bool) (agentsdk.ConversationRun, error) {
	var out agentsdk.ConversationRun

	c, err := s.get(ctx, tx, id, a)
	if err != nil {
		return out, err
	}
	old, err := s.runRow(ctx, tx, id, runID, a)
	if err != nil {
		return out, err
	}
	v := old
	background := v.Run.BackgroundTask != nil
	out = v.Run
	if resume {
		if task := v.Run.BackgroundTask; task != nil && task.DelegationID != "" {
			d, err := s.conversationDelegation(ctx, tx, task.DelegationID, a)
			if err != nil {
				return out, err
			}
			if d.TaskID != task.TaskID || d.ConversationID != v.Run.ConversationID || d.Brief.Version != task.BriefVersion || max(1, task.AgreementRevision) != d.AgreementRevision || len(d.PendingChanges) > 0 || d.Status != "paused" && d.Status != "failed" && d.Status != "running" && d.Status != "delivered" {
				return out, conversationError("conflict", "delegation_transition_invalid")
			}
			if v.Run.Terminal() || v.Run.Status == "needs_reconciliation" {
				previous := d.Revision
				d.Revision++
				d.Status = "running"
				d.UpdatedAt = time.Now().UTC()
				if err = s.saveConversationDelegation(ctx, tx, d, previous, a); err != nil {
					return out, err
				}
			}
		}
		if v.Run.Status == "waiting_user" || v.Run.Status == "waiting_confirmation" {
			return out, conversationError("conflict", "interaction_response_required")
		}
		if !v.Run.Terminal() && v.Run.Status != "needs_reconciliation" {
			return out, nil
		}
		if v.Run.Status == "completed" {
			return out, conversationError("conflict", "run_completed")
		}
		if c.Archived {
			return out, conversationError("conflict", "archived")
		}
		if i := v.Run.Interaction; i != nil && i.Kind != "reconciliation" && (i.Status == "cancelled" || i.Status == "expired" || i.Status == "rejected") {
			return out, conversationError("conflict", "interaction_closed")
		}
		if !background {
			ownsTail, tailErr := s.generatedMessagesOwnTail(ctx, tx, v)
			if tailErr != nil {
				return out, tailErr
			}
			if c.ActiveRunID != "" && !(c.ActiveRunID == runID && v.Run.Status == "needs_reconciliation") || !ownsTail {
				return out, conversationError("conflict", "run_superseded")
			}
		}
		if err = s.checkConversationQueueCapacity(ctx, tx, a); err != nil {
			return out, err
		}
		v.Run.Status = "queued"
		v.EligibleAt = time.Now().UTC()
		// Explicit resumption refreshes the trusted role selection only;
		// owner scope and frozen operations remain unchanged.
		v.Authority = a
		v.Run.ErrorCode = ""
		v.Run.DraftText, v.Run.DraftBytes = "", 0
		if !background {
			c.ActiveRunID = runID
		}
	} else {
		if v.Run.Terminal() {
			return out, nil
		}
		if err = s.interruptConversationWrites(ctx, tx, &v); err != nil {
			return out, err
		}
		v.Run.Status = "cancelled"
		if c.ActiveRunID == runID {
			c.ActiveRunID = ""
		}
		if err = s.closeRunInteraction(ctx, tx, &v, "cancelled"); err != nil {
			return out, err
		}
	}
	v.Fence++
	v.Owner = ""
	v.Expires = 0
	if !background {
		if err = s.save(ctx, tx, c, c.Revision, a); err != nil {
			return out, err
		}
	}
	if err = s.event(ctx, tx, &v, "run."+v.Run.Status, map[string]any{"attempt": v.Run.Attempt, "draft_reset": resume}); err != nil {
		return out, err
	}
	if v.Run.BackgroundTask != nil {
		if resume {
			err = s.resumeConversationTask(ctx, tx, v.Run, v.Authority)
		} else {
			err = s.finishConversationTask(ctx, tx, v.Run, v.Authority, "")
		}
		if err != nil {
			return out, err
		}
	}
	out = v.Run
	return out, s.saveRun(ctx, tx, v, old)
}

func (s *ConversationStore) Events(ctx context.Context, id, runID string, after int64, limit int, a agentsdk.ConversationAuthority) (agentsdk.ConversationEventPage, error) {
	out := agentsdk.ConversationEventPage{Items: []agentsdk.ConversationEvent{}, NextSeq: after}
	if _, err := s.Get(ctx, id, a); err != nil {
		return out, err
	}
	row, err := s.runRow(ctx, s.store.Database(), id, runID, a)
	if err != nil {
		return out, err
	}
	if after > row.EventSeq {
		return out, conversationError("bad_request", "cursor_invalid")
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns("payload_json").Where(query.And(conversationItemScope(a, id, conversationItemRunEvent), query.Equal("run_id", runID), query.GreaterThan("seq", after), query.LessThanOrEqual("seq", row.EventSeq))).OrderBy(query.Ascending("seq")).Limit(conversationLimit(limit)).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var e agentsdk.ConversationEvent
		if err = rows.Scan(&raw); err != nil {
			return out, err
		}
		if err = unmarshalDurableJSON(raw, &e); err != nil {
			return out, err
		}
		out.Items = append(out.Items, e)
		out.NextSeq = e.Seq
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	out.Terminal = row.Run.Terminal() && out.NextSeq >= row.EventSeq
	return out, nil
}

var _ agentpersistence.ConversationRepository = (*ConversationStore)(nil)
