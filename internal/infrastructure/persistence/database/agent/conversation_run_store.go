package agent

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-foundation/requestcontext"
	"github.com/domainry/domainry-foundation/telemetry"
	"github.com/domainry/domainry-orm/query"
)

type conversationRunRow struct {
	Run                      agentsdk.ConversationRun
	HarnessEnvelope          *harness.RunEnvelope
	Authority                agentsdk.ConversationAuthority
	Owner                    string
	Fence, Expires, EventSeq int64
	TraceContext             json.RawMessage
	DurablePayload           json.RawMessage
	EligibleAt               time.Time
	KernelStatus             harness.RunState
	KernelAttemptNumber      uint32
	KernelRetryAt            int64
	ModelPresent             bool
	ModelRunAttempt          int
	ModelStep                int
	ModelAttempt             int
	ModelProviderCalls       int
}

type conversationRunDurablePayload struct {
	Agent          *agentsdk.ConversationAgentSnapshot     `json:"agent,omitempty"`
	Lifecycle      *agentsdk.ConversationLifecycleManifest `json:"lifecycle,omitempty"`
	Plan           *agentsdk.ConversationRunPlan           `json:"plan,omitempty"`
	Steps          []agentsdk.ConversationStepView         `json:"steps,omitempty"`
	Interaction    *agentsdk.ConversationInteraction       `json:"interaction,omitempty"`
	WriteScope     *agentsdk.ConversationWriteScope        `json:"write_scope,omitempty"`
	BackgroundTask *agentsdk.ConversationTaskExecution     `json:"background_task,omitempty"`
	Usage          map[string]any                          `json:"usage,omitempty"`
	Context        *agentsdk.ConversationContextView       `json:"context,omitempty"`
	Memory         *agentsdk.AgentMemoryEvidence           `json:"memory,omitempty"`
	TraceContext   json.RawMessage                         `json:"_domainry_trace_context,omitempty"`
}

var _ enterpriseconversation.RunRepository = (*ConversationStore)(nil)
var _ dataaccess.ConversationRunProgressBatchAppender = (*ConversationStore)(nil)

var conversationRunSnapshotColumns = []string{
	"payload_json", "harness_envelope_json", "request_hash", "lease_owner", "fencing_token", "lease_expires_at", "event_seq",
	"kernel_status", "kernel_attempt_number", "kernel_retry_at",
	"conversation_model_present", "conversation_model_run_attempt", "conversation_model_step", "conversation_model_attempt",
}

var conversationRunAuthorityColumns = []string{"owner_key", "runtime_id", "authority_tenant_id", "user_id", "role_key"}

type conversationRunAuthorityProjection struct {
	ownerKey, runtimeID, tenantID, userID, roleKey string
}

func (projection *conversationRunAuthorityProjection) destinations() []any {
	return []any{&projection.ownerKey, &projection.runtimeID, &projection.tenantID, &projection.userID, &projection.roleKey}
}

func (projection conversationRunAuthorityProjection) authority() (agentsdk.ConversationAuthority, error) {
	authority := agentsdk.ConversationAuthority{
		Known: true, RuntimeID: projection.runtimeID, TenantID: projection.tenantID,
		UserID: projection.userID, RoleKey: projection.roleKey,
	}
	if conversationAuthority(authority) != nil || conversationOwner(authority) != projection.ownerKey {
		return agentsdk.ConversationAuthority{}, fmt.Errorf("Conversation Run authority physical projection drift")
	}
	return authority, nil
}

var conversationRunColumns = append(append([]string(nil), conversationRunSnapshotColumns...),
	"scope_key", "tenant_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "conversation_agent_id", "status",
	"conversation_attempt", "conversation_user_seq", "conversation_assistant_message_id", "conversation_last_input_seq", "conversation_error_code",
	"conversation_draft_text", "conversation_draft_bytes", "conversation_draft_message_id", "conversation_draft_message_seq", "conversation_model", "conversation_eligible_at",
	"created_at", "updated_at",
)

var conversationRunExecutionProjectionColumns = []string{
	"conversation_attempt", "conversation_user_seq", "conversation_assistant_message_id", "conversation_last_input_seq", "conversation_error_code",
	"conversation_draft_text", "conversation_draft_bytes", "conversation_draft_message_id", "conversation_draft_message_seq", "conversation_model", "conversation_eligible_at",
}

func appendConversationRunExecutionProjectionColumns(columns []string) []string {
	return append(columns, conversationRunExecutionProjectionColumns...)
}

func appendConversationRunExecutionProjectionValues(values []any, run agentsdk.ConversationRun) []any {
	return append(values, run.Attempt, run.UserSeq, run.AssistantMessageID, run.LastInputSeq, run.ErrorCode,
		run.DraftText, run.DraftBytes, run.DraftMessageID, run.DraftMessageSeq, run.Model, run.CreatedAt.UnixMilli())
}

type conversationRunPhysicalProjection struct {
	scopeKey, tenantID, runID, idempotencyKey    string
	ownerKey, conversationID, runtimeID, agentID string
	authorityTenantID, userID, roleKey           string
	status                                       string
	attempt, userSeq, lastInputSeq               int64
	assistantMessageID, errorCode                string
	draftText, draftMessageID, model             string
	draftBytes, draftMessageSeq, eligibleAt      int64
	createdAt, updatedAt                         int64
}

func conversationRunAgentID(run agentsdk.ConversationRun) string {
	if run.Agent == nil || strings.TrimSpace(run.Agent.ID) == "" {
		return "default"
	}
	return run.Agent.ID
}

func conversationRunScope(a agentsdk.ConversationAuthority, conversationID string) query.Predicate {
	return query.And(agentRunKindPredicate(agentRunKindConversation), conversationScope(a, conversationID))
}

func conversationRunScopeKey(a agentsdk.ConversationAuthority, conversationID string) string {
	return enterpriseconversation.RunScopeKey(a, conversationID)
}

func conversationRunTenantKey(a agentsdk.ConversationAuthority) string {
	return conversationStringsHash(a.RuntimeID, a.TenantID)
}

func scanConversationRun(row interface{ Scan(...any) error }) (conversationRunRow, error) {
	var owner string
	var fence, expires, eventSeq, kernelAttemptNumber, nextAttemptAt int64
	var modelRunAttempt, modelStep, modelAttempt int64
	var modelPresent bool
	var raw, envelope []byte
	var requestHash, kernelStatus string
	var physical conversationRunPhysicalProjection
	err := row.Scan(
		&raw, &envelope, &requestHash, &owner, &fence, &expires, &eventSeq, &kernelStatus, &kernelAttemptNumber, &nextAttemptAt,
		&modelPresent, &modelRunAttempt, &modelStep, &modelAttempt,
		&physical.scopeKey, &physical.tenantID, &physical.runID, &physical.idempotencyKey, &physical.ownerKey, &physical.conversationID,
		&physical.runtimeID, &physical.authorityTenantID, &physical.userID, &physical.roleKey, &physical.agentID, &physical.status,
		&physical.attempt, &physical.userSeq, &physical.assistantMessageID, &physical.lastInputSeq, &physical.errorCode,
		&physical.draftText, &physical.draftBytes, &physical.draftMessageID, &physical.draftMessageSeq, &physical.model, &physical.eligibleAt,
		&physical.createdAt, &physical.updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return conversationRunRow{}, conversationError("not_found", "run_not_found")
	}
	if err != nil {
		return conversationRunRow{}, err
	}
	authority, err := (conversationRunAuthorityProjection{
		ownerKey: physical.ownerKey, runtimeID: physical.runtimeID, tenantID: physical.authorityTenantID,
		userID: physical.userID, roleKey: physical.roleKey,
	}).authority()
	if err != nil {
		return conversationRunRow{}, err
	}
	value, err := decodeConversationRun(raw, envelope, authority, requestHash, owner, fence, expires, eventSeq, kernelStatus, kernelAttemptNumber, nextAttemptAt, physical)
	if err != nil {
		return conversationRunRow{}, err
	}
	if err = physical.validate(value); err != nil {
		return conversationRunRow{}, err
	}
	if modelRunAttempt < math.MinInt32 || modelRunAttempt > math.MaxInt32 || modelStep < math.MinInt32 || modelStep > math.MaxInt32 || modelAttempt < 0 || modelAttempt > math.MaxInt32 ||
		!modelPresent && (modelRunAttempt != 0 || modelStep != 0 || modelAttempt != 0) || modelPresent && (modelRunAttempt <= 0 || modelAttempt <= 0) {
		return conversationRunRow{}, fmt.Errorf("Conversation Run current Model coordinate physical projection drift")
	}
	value.ModelPresent, value.ModelRunAttempt, value.ModelStep, value.ModelAttempt = modelPresent, int(modelRunAttempt), int(modelStep), int(modelAttempt)
	return value, nil
}

func (physical conversationRunPhysicalProjection) validate(value conversationRunRow) error {
	run, authority := value.Run, value.Authority
	if physical.scopeKey != conversationRunScopeKey(authority, run.ConversationID) || physical.tenantID != conversationRunTenantKey(authority) ||
		physical.runID != run.ID || physical.idempotencyKey != run.ClientMessageID || physical.ownerKey != conversationOwner(authority) ||
		physical.conversationID != run.ConversationID || physical.runtimeID != authority.RuntimeID || physical.authorityTenantID != authority.TenantID ||
		physical.userID != authority.UserID || physical.roleKey != authority.RoleKey ||
		physical.agentID != conversationRunAgentID(run) || physical.status != run.Status || physical.attempt != int64(run.Attempt) ||
		physical.userSeq != run.UserSeq || physical.assistantMessageID != run.AssistantMessageID || physical.lastInputSeq != run.LastInputSeq || physical.errorCode != run.ErrorCode ||
		physical.draftText != run.DraftText || physical.draftBytes != int64(run.DraftBytes) || physical.draftMessageID != run.DraftMessageID || physical.draftMessageSeq != run.DraftMessageSeq || physical.model != run.Model ||
		physical.createdAt != run.CreatedAt.UnixMilli() || physical.updatedAt != run.UpdatedAt.UnixMilli() {
		return fmt.Errorf("Conversation Run physical projection drift for run %q", physical.runID)
	}
	return nil
}

func decodeConversationRun(raw, envelopeJSON []byte, authority agentsdk.ConversationAuthority, requestHash, owner string, fence, expires, eventSeq int64, kernelStatus string, kernelAttemptNumber, nextAttemptAt int64, physical conversationRunPhysicalProjection) (conversationRunRow, error) {
	parsedKernelStatus, validKernelStatus := harness.ParseRunStateProjection(kernelStatus)
	v := conversationRunRow{Authority: authority, Owner: owner, Fence: fence, Expires: expires, EventSeq: eventSeq, KernelStatus: parsedKernelStatus, KernelRetryAt: nextAttemptAt}
	if !validKernelStatus {
		return v, fmt.Errorf("Conversation Run Kernel status physical projection drift")
	}
	if kernelAttemptNumber < 0 || kernelAttemptNumber > math.MaxUint32 {
		return v, fmt.Errorf("Conversation Run Kernel attempt physical projection drift")
	}
	v.KernelAttemptNumber = uint32(kernelAttemptNumber)
	var durable conversationRunDurablePayload
	if err := unmarshalDurableJSON(raw, &durable); err != nil {
		return v, err
	}
	if physical.attempt < 0 || physical.attempt > math.MaxInt32 || physical.userSeq < 0 || physical.lastInputSeq < 0 ||
		physical.draftBytes < 0 || physical.draftBytes > math.MaxInt || int64(len(physical.draftText)) != physical.draftBytes || physical.draftMessageSeq < 0 || physical.eligibleAt <= 0 {
		return v, fmt.Errorf("Conversation Run physical execution projection drift")
	}
	v.Run = agentsdk.ConversationRun{
		ID: physical.runID, ConversationID: physical.conversationID, ClientMessageID: physical.idempotencyKey, RequestHash: requestHash,
		Agent: durable.Agent, Lifecycle: durable.Lifecycle, Status: physical.status, UserSeq: physical.userSeq,
		AssistantMessageID: physical.assistantMessageID, Attempt: int(physical.attempt), DraftText: physical.draftText, DraftBytes: int(physical.draftBytes),
		DraftMessageID: physical.draftMessageID, DraftMessageSeq: physical.draftMessageSeq, LastEventSeq: eventSeq,
		Plan: durable.Plan, Steps: durable.Steps, Interaction: durable.Interaction, LastInputSeq: physical.lastInputSeq,
		WriteScope: durable.WriteScope, BackgroundTask: durable.BackgroundTask, Model: physical.model, Usage: durable.Usage,
		Context: durable.Context, Memory: durable.Memory, ErrorCode: physical.errorCode,
		CreatedAt: time.UnixMilli(physical.createdAt).UTC(), UpdatedAt: time.UnixMilli(physical.updatedAt).UTC(),
	}
	if v.KernelStatus == harness.RunStateRetryScheduled && v.KernelRetryAt <= 0 || v.KernelStatus != harness.RunStateRetryScheduled && v.KernelRetryAt != 0 {
		return v, fmt.Errorf("Conversation Run retry physical projection drift")
	}
	if len(envelopeJSON) > 0 {
		var envelope harness.RunEnvelope
		if err := unmarshalDurableJSON(envelopeJSON, &envelope); err != nil {
			return v, fmt.Errorf("decode durable Harness envelope: %w", err)
		}
		v.HarnessEnvelope = cloneHarnessRunEnvelope(&envelope)
	}
	v.TraceContext = append(json.RawMessage(nil), durable.TraceContext...)
	v.DurablePayload = append(json.RawMessage(nil), raw...)
	v.EligibleAt = time.UnixMilli(physical.eligibleAt).UTC()
	v.Run.RequestHash = requestHash
	v.Run.LastEventSeq = v.EventSeq
	return v, nil
}

func conversationRunPayload(v conversationRunRow) ([]byte, error) {
	raw, err := marshalDurableJSON(conversationRunDurableState(v))
	if err != nil {
		return nil, fmt.Errorf("encode durable Conversation Run %s: %w", v.Run.ID, err)
	}
	return raw, nil
}

func conversationRunDurableState(v conversationRunRow) conversationRunDurablePayload {
	return conversationRunDurablePayload{
		Agent: v.Run.Agent, Lifecycle: v.Run.Lifecycle, Plan: v.Run.Plan, Steps: v.Run.Steps,
		Interaction: v.Run.Interaction, WriteScope: v.Run.WriteScope, BackgroundTask: v.Run.BackgroundTask,
		Usage: v.Run.Usage, Context: v.Run.Context, Memory: v.Run.Memory,
		TraceContext: append(json.RawMessage(nil), v.TraceContext...),
	}
}

func cloneHarnessRunEnvelope(envelope *harness.RunEnvelope) *harness.RunEnvelope {
	if envelope == nil {
		return nil
	}
	copy := envelope.Clone()
	return &copy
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

func (s *ConversationStore) claimedRunRow(ctx context.Context, tx *sql.Tx, id, runID string, a agentsdk.ConversationAuthority) (conversationRunRow, error) {
	if tx == nil || s == nil || s.store == nil || s.store.DatabaseEngine() == nil {
		return conversationRunRow{}, fmt.Errorf("Conversation claimed Run database engine is unavailable")
	}
	builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns(conversationRunColumns...).
		Where(query.And(conversationRunScope(a, id), query.Equal("run_id", runID)))
	locked, err := s.store.DatabaseEngine().ApplyClaimLock(builder, false)
	if err != nil {
		return conversationRunRow{}, fmt.Errorf("apply Conversation claimed Run lock: %w", err)
	}
	statement, args, err := locked.Build()
	if err != nil {
		return conversationRunRow{}, err
	}
	return scanConversationRun(tx.QueryRowContext(ctx, statement, args...))
}
func (s *ConversationStore) Run(ctx context.Context, id, runID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	if _, err := s.Get(ctx, id, a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	v, err := s.runRow(ctx, s.store.Database(), id, runID, a)
	if err != nil {
		return v.Run, err
	}
	if err = s.hydrateConversationModelAttempts(ctx, &v); err != nil {
		return v.Run, err
	}
	err = s.projectConversationRunAudit(ctx, &v.Run, a)
	if err == nil {
		v.Run.Metrics.ModelCalls = v.ModelProviderCalls
	}
	return v.Run, err
}
func (s *ConversationStore) saveRun(ctx context.Context, tx *sql.Tx, v, old conversationRunRow) error {
	return s.saveRunState(ctx, tx, v, old, false, conversationRunPayloadAuto)
}

func (s *ConversationStore) saveClaimedRun(ctx context.Context, tx *sql.Tx, v, old conversationRunRow) error {
	return s.saveRunState(ctx, tx, v, old, true, conversationRunPayloadProjectionOnly)
}

func (s *ConversationStore) saveRunProjection(ctx context.Context, tx *sql.Tx, v, old conversationRunRow) error {
	return s.saveRunState(ctx, tx, v, old, false, conversationRunPayloadProjectionOnly)
}

type conversationRunPayloadMode uint8

const (
	conversationRunPayloadAuto conversationRunPayloadMode = iota
	conversationRunPayloadProjectionOnly
)

func conversationRunPayloadUpdate(v, old conversationRunRow, mode conversationRunPayloadMode) ([]byte, bool, error) {
	if mode == conversationRunPayloadProjectionOnly {
		return nil, false, nil
	}
	payload, err := conversationRunPayload(v)
	if err != nil {
		return nil, false, err
	}
	return payload, !bytes.Equal(payload, old.DurablePayload), nil
}

func (s *ConversationStore) saveRunState(ctx context.Context, tx *sql.Tx, v, old conversationRunRow, bindKernelFence bool, payloadMode conversationRunPayloadMode) error {
	builder, err := s.conversationRunStateUpdateBuilder(&v, old, bindKernelFence, payloadMode)
	if err != nil {
		return err
	}
	q, args, err := builder.Build()
	if err = conversationCAS(ctx, tx, q, args, err); err != nil {
		return err
	}
	if v.Run.Status == "queued" {
		if err = s.persistConversationReadyQueue(ctx, tx, conversationReadyCandidateFromRow(v), 0, v.Run.CreatedAt.UnixMilli(), v.Run.UpdatedAt.UnixMilli()); err != nil {
			return err
		}
	} else if old.Run.Status == "queued" || old.Owner == "" {
		if err = s.removeConversationReadyQueue(ctx, tx, conversationRunScopeKey(v.Authority, v.Run.ConversationID), v.Run.ID); err != nil {
			return err
		}
	}
	if old.Run.Status == "running" && v.Run.Terminal() && conversationRunAgentID(old.Run) != "default" {
		return s.wakeConversationAgentReadyQueue(ctx, tx, old)
	}
	return nil
}

func (s *ConversationStore) conversationRunStateUpdateBuilder(v *conversationRunRow, old conversationRunRow, bindKernelFence bool, payloadMode conversationRunPayloadMode) (*query.UpdateBuilder, error) {
	if v == nil {
		return nil, fmt.Errorf("Conversation Run state update is unavailable")
	}
	if conversationOwner(v.Authority) != conversationOwner(old.Authority) {
		return nil, conversationError("forbidden", "authority_invalid")
	}
	v.Run.UpdatedAt = time.Now().UTC()
	payload, payloadChanged, err := conversationRunPayloadUpdate(*v, old, payloadMode)
	if err != nil {
		return nil, err
	}
	builder := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).Set("authority_tenant_id", v.Authority.TenantID).Set("user_id", v.Authority.UserID).Set("role_key", v.Authority.RoleKey).Set("conversation_agent_id", conversationRunAgentID(v.Run)).Set("status", v.Run.Status).Set("memory_candidate_state", memoryCandidateState(v.Run.Memory)).Set("lease_owner", v.Owner).Set("fencing_token", v.Fence).Set("lease_expires_at", v.Expires).Set("event_seq", v.EventSeq).
		Set("conversation_attempt", v.Run.Attempt).Set("conversation_user_seq", v.Run.UserSeq).Set("conversation_assistant_message_id", v.Run.AssistantMessageID).Set("conversation_last_input_seq", v.Run.LastInputSeq).Set("conversation_error_code", v.Run.ErrorCode).Set("updated_at", v.Run.UpdatedAt.UnixMilli()).
		Set("conversation_draft_text", v.Run.DraftText).Set("conversation_draft_bytes", v.Run.DraftBytes).Set("conversation_draft_message_id", v.Run.DraftMessageID).Set("conversation_draft_message_seq", v.Run.DraftMessageSeq).Set("conversation_model", v.Run.Model).Set("conversation_eligible_at", v.EligibleAt.UnixMilli()).
		Set("conversation_model_present", v.ModelPresent).Set("conversation_model_run_attempt", v.ModelRunAttempt).Set("conversation_model_step", v.ModelStep).Set("conversation_model_attempt", v.ModelAttempt)
	// Compare against the immutable bytes read from the database. Run rows are
	// copied by value throughout the transition code, so slices and maps in an
	// in-memory "old" value may share backing storage with the candidate and
	// cannot safely serve as a dirty-check baseline.
	if payloadChanged {
		builder.Set("payload_json", payload)
	}
	if bindKernelFence {
		builder.Set("kernel_lease_owner", v.Owner).Set("kernel_fencing_token", v.Fence)
	}
	return builder.Where(query.And(conversationRunScope(old.Authority, v.Run.ConversationID), query.Equal("run_id", v.Run.ID), query.Equal("fencing_token", old.Fence), query.Equal("status", old.Run.Status), query.Equal("event_seq", old.EventSeq))), nil
}

func (s *ConversationStore) wakeConversationAgentReadyQueue(ctx context.Context, tx *sql.Tx, released conversationRunRow) error {
	scope := query.Or(
		query.Equal("owner_key", conversationOwner(released.Authority)),
		query.And(query.Equal("runtime_id", released.Authority.RuntimeID), query.Equal("tenant_id", conversationRunTenantKey(released.Authority))),
	)
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).Set("ready_at", int64(0)).Where(query.And(
		agentRunKindPredicate(agentRunKindConversation), scope, query.Equal("conversation_agent_id", conversationRunAgentID(released.Run)),
		query.Equal("status", "queued"), query.GreaterThan("ready_at", int64(0)), query.Equal("kernel_retry_at", int64(0)),
	)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation Agent Ready Queue wake-up: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("wake Conversation Agent Ready Queue: %w", err)
	}
	wakeRunAlias := "conversation_wake_run"
	wakeCandidate := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(wakeRunAlias).Columns("run_id").Where(query.And(
		agentRunKindPredicate(agentRunKindConversation), scope, query.Equal("conversation_agent_id", conversationRunAgentID(released.Run)),
		query.Equal("status", "queued"), query.Equal("ready_at", int64(0)), query.Equal("kernel_retry_at", int64(0)),
		query.EqualExpressions(query.QualifiedColumn(wakeRunAlias, "scope_key"), query.TableColumn(agentConversationReadyQueueTable, "scope_key")),
		query.EqualExpressions(query.QualifiedColumn(wakeRunAlias, "run_id"), query.TableColumn(agentConversationReadyQueueTable, "run_id")),
	)).Limit(1)
	queueStatement, queueArgs, queueErr := query.NewUpdateBuilder(s.store.Renderer(), agentConversationReadyQueueTable).
		Set("ready_at", int64(0)).Set("updated_at", time.Now().UTC().UnixMilli()).Where(query.ExistsSubquery(wakeCandidate)).Build()
	if queueErr != nil {
		return fmt.Errorf("build Conversation ready projection wake-up: %w", queueErr)
	}
	if _, queueErr = tx.ExecContext(ctx, queueStatement, queueArgs...); queueErr != nil {
		return fmt.Errorf("wake Conversation ready projection: %w", queueErr)
	}
	return nil
}
func (s *ConversationStore) event(ctx context.Context, tx *sql.Tx, v *conversationRunRow, kind string, data map[string]any) error {
	compaction, err := newConversationCompactionProjection(kind, data, v.Run.Attempt)
	if err != nil {
		return err
	}
	if err := projectConversationExecutionEvent(&v.Run, kind, data); err != nil {
		return err
	}
	if err := s.recordGeneratedMessageEvent(ctx, tx, v, kind, data); err != nil {
		return err
	}
	if kind == "model.generation.started" {
		var coordinate struct {
			RunAttempt   int `json:"attempt"`
			Step         int `json:"step"`
			ModelAttempt int `json:"model_attempt"`
		}
		raw, err := marshalDurableJSON(data)
		if err != nil {
			return fmt.Errorf("encode Conversation current Model coordinate: %w", err)
		}
		if err = unmarshalDurableJSON(raw, &coordinate); err != nil {
			return fmt.Errorf("decode Conversation current Model coordinate: %w", err)
		}
		if coordinate.RunAttempt <= 0 || coordinate.ModelAttempt <= 0 || coordinate.Step < -4096 || coordinate.Step > 4096 {
			return conversationError("bad_request", "model_generation_event_invalid")
		}
		v.ModelPresent, v.ModelRunAttempt, v.ModelStep, v.ModelAttempt = true, coordinate.RunAttempt, coordinate.Step, coordinate.ModelAttempt
	}
	v.EventSeq++
	v.Run.LastEventSeq = v.EventSeq
	v.Run.UpdatedAt = time.Now().UTC()
	e := agentsdk.ConversationEvent{RunID: v.Run.ID, Seq: v.EventSeq, Type: kind, Data: data, CreatedAt: time.Now().UTC()}
	itemKey := conversationRunEventItemKey(v.Run.ID, e.Seq)
	columns := []string{"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "created_at", "payload_json"}
	columns = append(columns, conversationCompactionProjectionColumns...)
	values := []any{conversationOwner(v.Authority), v.Run.ConversationID, conversationItemRunEvent, itemKey, itemKey, v.Run.ID, e.Seq, e.CreatedAt.UnixMilli(), conversationJSONParam(e)}
	values = append(values, compaction.values()...)
	q, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationItemTable).Columns(columns...).Values(values...).Build()
	return conversationExec(ctx, tx, q, args, err)
}

type conversationToolRejectionEvent struct {
	Step              int
	CallID, Tool      string
	Status, ErrorCode string
}

// toolRejectionEventsBatch applies every projection in order in memory, then
// persists the immutable audit events with one multi-row INSERT. Rejected
// calls cannot produce generated-message or compaction projections, so this
// specialized path avoids N calls to the single-event persistence method.
func (s *ConversationStore) toolRejectionEventsBatch(ctx context.Context, tx *sql.Tx, row *conversationRunRow, events []conversationToolRejectionEvent) error {
	if len(events) == 0 {
		return nil
	}
	columns := []string{"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "created_at", "payload_json"}
	columns = append(columns, conversationCompactionProjectionColumns...)
	insert := query.NewInsertBuilder(s.store.Renderer(), conversationItemTable).Columns(columns...)
	for _, event := range events {
		data := map[string]any{
			"step": event.Step, "call_id": event.CallID, "tool": event.Tool,
			"status": event.Status, "error_code": event.ErrorCode, "attempt": row.Run.Attempt,
		}
		if err := projectConversationExecutionEvent(&row.Run, "tool.rejected", data); err != nil {
			return err
		}
		createdAt := time.Now().UTC()
		row.EventSeq++
		row.Run.LastEventSeq, row.Run.UpdatedAt = row.EventSeq, createdAt
		durable := agentsdk.ConversationEvent{RunID: row.Run.ID, Seq: row.EventSeq, Type: "tool.rejected", Data: data, CreatedAt: createdAt}
		itemKey := conversationRunEventItemKey(row.Run.ID, durable.Seq)
		values := []any{conversationOwner(row.Authority), row.Run.ConversationID, conversationItemRunEvent, itemKey, itemKey, row.Run.ID, durable.Seq, createdAt.UnixMilli(), conversationJSONParam(durable)}
		values = append(values, (conversationCompactionProjection{}).values()...)
		insert.Values(values...)
	}
	statement, args, err := insert.Build()
	return conversationExec(ctx, tx, statement, args, err)
}
func (s *ConversationStore) Enqueue(ctx context.Context, id string, in agentsdk.ConversationSend, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	return s.enqueueConversationRun(ctx, id, agentsdk.Conversation{}, in, a, nil)
}

// EnqueueConversationRun accepts the Conversation snapshot already authorized
// by the application. The admission transaction still owns the revision CAS;
// a concurrent Conversation change therefore cannot commit stale state.
func (s *ConversationStore) EnqueueConversationRun(ctx context.Context, conversation agentsdk.Conversation, in agentsdk.ConversationSend, a agentsdk.ConversationAuthority, envelope harness.RunEnvelope) (agentsdk.ConversationRun, error) {
	if err := envelope.Validate(); err != nil || envelope.Mode() != harness.RunModeInteractive || envelope.Input().Contract() != "enterprise.conversation.run-input" {
		return agentsdk.ConversationRun{}, conversationError("bad_request", "harness_envelope_invalid")
	}
	if conversation.ID == "" || conversation.Revision < 1 || conversation.RuntimeID != a.RuntimeID || conversation.TenantID != a.TenantID || conversation.UserID != a.UserID {
		return agentsdk.ConversationRun{}, conversationError("bad_request", "conversation_snapshot_invalid")
	}
	return s.enqueueConversationRun(ctx, conversation.ID, conversation, in, a, &envelope)
}

func (s *ConversationStore) enqueueConversationRun(ctx context.Context, id string, prepared agentsdk.Conversation, in agentsdk.ConversationSend, a agentsdk.ConversationAuthority, envelope *harness.RunEnvelope) (agentsdk.ConversationRun, error) {
	var out agentsdk.ConversationRun
	if !validStoredConversationReferences(in.References) || len(in.Content) > 0 && !validStoredConversationContent("user", in.Message, in.Content, id, false) {
		return out, conversationError("bad_request", "message_content_invalid")
	}
	requestHash, err := conversationValueHash(in)
	if err != nil {
		return out, fmt.Errorf("hash Conversation Run request: %w", err)
	}
	err = s.capacityTransaction(ctx, func(tx *sql.Tx) error {
		c := prepared
		if c.ID == "" || c.DelegationID != "" || c.Archived || c.ActiveRunID != "" {
			c, err = s.get(ctx, tx, id, a)
			if err != nil {
				return err
			}
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.And(conversationRunScope(a, id), query.Equal("idempotency_key", in.ClientMessageID))).Build()
		if err != nil {
			return err
		}
		previous, err := scanConversationRun(tx.QueryRowContext(ctx, q, args...))
		if err == nil {
			if previous.Run.RequestHash != requestHash || envelope != nil && (previous.HarnessEnvelope == nil || !previous.HarnessEnvelope.Equal(*envelope)) {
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
		runID := conversationID("crun_")
		if envelope != nil {
			runID = string(envelope.ID())
		}
		v := conversationRunRow{Authority: a, HarnessEnvelope: cloneHarnessRunEnvelope(envelope), Owner: enterpriseconversation.RunLeaseOwner(runID), Fence: 1, Run: agentsdk.ConversationRun{ID: runID, Agent: in.ExecutionAgent, Lifecycle: in.ExecutionLifecycle, ConversationID: id, ClientMessageID: in.ClientMessageID, RequestHash: requestHash, Status: "queued", UserSeq: c.LastSeq + 1, CreatedAt: now, UpdatedAt: now}}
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
		payload, err := conversationRunPayload(v)
		if err != nil {
			return err
		}
		harnessAdmission, admissionErr := newHarnessAdmissionRecord(harness.RunID(v.Run.ID), envelope)
		if admissionErr != nil {
			return admissionErr
		}
		if admissionErr = s.store.prepareHarnessChildAdmission(ctx, tx, agentRunKindConversation, conversationRunScopeKey(a, id), conversationRunTenantKey(a), v.Run.ID, &harnessAdmission); admissionErr != nil {
			return fmt.Errorf("admit Conversation child Run: %w", admissionErr)
		}
		baseColumns := appendConversationRunExecutionProjectionColumns([]string{"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "conversation_agent_id", "request_hash", "status", "lease_owner", "fencing_token", "lease_expires_at", "event_seq"})
		baseValues := appendConversationRunExecutionProjectionValues([]any{agentRunKindConversation, conversationRunScopeKey(a, id), conversationRunTenantKey(a), v.Run.ID, in.ClientMessageID, conversationOwner(a), id, a.RuntimeID, a.TenantID, a.UserID, a.RoleKey, conversationRunAgentID(v.Run), requestHash, "queued", v.Owner, v.Fence, 0, v.EventSeq}, v.Run)
		columns := appendHarnessAdmissionColumns(baseColumns, "kernel_lease_owner", "kernel_fencing_token", "created_at", "updated_at", "payload_json")
		values := appendHarnessAdmissionValues(baseValues, harnessAdmission, v.Owner, v.Fence, v.Run.CreatedAt.UnixMilli(), v.Run.UpdatedAt.UnixMilli(), payload)
		q, args, err = query.NewInsertBuilder(s.store.Renderer(), agentRunTable).Columns(columns...).Values(values...).Build()
		out = v.Run
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return err
		}
		return s.persistConversationReadyQueue(ctx, tx, conversationReadyCandidateFromRow(v), 0, v.Run.CreatedAt.UnixMilli(), v.Run.UpdatedAt.UnixMilli())
	})
	return out, err
}
func (s *ConversationStore) Claim(ctx context.Context, runtimeID, owner string, ttl time.Duration) (agentpersistence.ConversationClaim, bool, error) {
	var claim agentpersistence.ConversationClaim
	found := false
	if runtimeID == "" || owner == "" || ttl <= 0 {
		return claim, false, conversationError("bad_request", "claim_invalid")
	}
	err := s.claimTransaction(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		turn, turnErr := s.readyQueue.lockTurn(ctx, tx, agentRunKindConversation, runtimeID, now)
		if turnErr != nil {
			return turnErr
		}
		var candidate conversationClaimCandidate
		candidateFound := false
		var candidateErr error
		if turn.recoveryProbeDue(now, ttl) {
			probeLocked, lockErr := s.readyQueue.tryLockRecoveryProbe(ctx, tx, turn)
			if lockErr != nil {
				return lockErr
			}
			if probeLocked {
				candidate, candidateFound, candidateErr = s.selectConversationTakeoverCandidate(ctx, tx, runtimeID, now)
				if candidateErr != nil {
					return candidateErr
				}
				if !candidateFound {
					if candidateErr = s.readyQueue.markRecoveryProbe(ctx, tx, turn, now); candidateErr != nil {
						return candidateErr
					}
				}
			}
		}
		if !candidateFound {
			candidate, candidateFound, candidateErr = s.selectConversationClaimCandidate(ctx, tx, runtimeID, now)
		}
		if candidateErr != nil || !candidateFound {
			return candidateErr
		}
		authority := candidate.row.Authority
		if authority.RuntimeID != runtimeID {
			return conversationError("forbidden", "runtime_denied")
		}
		old := candidate.row
		if old.Fence != candidate.fence || old.Run.Status != candidate.status || string(old.KernelStatus) != candidate.kernelStatus || conversationRunAgentID(old.Run) != candidate.agentID {
			return fmt.Errorf("Conversation Ready Queue physical projection drift for run %q", candidate.runID)
		}
		capacityGuard, capacityErr := s.acquireConversationClaimCapacityGuard(ctx, tx, old)
		if capacityErr != nil {
			return capacityErr
		}
		if !capacityGuard {
			return nil
		}
		available, nextReadyAt, capacityErr := s.peerAgentCapacity(ctx, tx, old)
		if capacityErr != nil {
			return capacityErr
		}
		if !available {
			return s.deferConversationClaimCandidate(ctx, tx, old, nextReadyAt, now)
		}
		conversation, getErr := s.get(ctx, tx, old.Run.ConversationID, old.Authority)
		if getErr != nil {
			return getErr
		}
		if old.Run.BackgroundTask == nil && conversation.ActiveRunID != old.Run.ID {
			return conversationError("conflict", "run_superseded")
		}
		v := old
		v.Owner = owner
		v.Fence++
		v.Expires = now.Add(ttl).UnixMilli()
		resumingRetry := old.KernelStatus == harness.RunStateRetryScheduled
		recoveringSettledModelAttempt := false
		if old.Run.Status == "running" && old.ModelPresent && old.ModelRunAttempt == old.Run.Attempt && old.ModelAttempt > 0 {
			var loadErr error
			recoveringSettledModelAttempt, loadErr = s.settledConversationModelAttempt(ctx, tx, old)
			if loadErr != nil {
				return loadErr
			}
		}
		preserveAttempt := resumingRetry || recoveringSettledModelAttempt
		v.Run.Status = "running"
		if !preserveAttempt {
			v.Run.Attempt++
			v.Run.DraftText, v.Run.DraftBytes = "", 0
			v.ModelPresent, v.ModelRunAttempt, v.ModelStep, v.ModelAttempt = false, 0, 0, 0
		}
		if capacityErr = s.checkConversationRunningCapacity(ctx, tx, old.Authority); capacityErr != nil {
			var coded *agentsdk.Error
			if errors.As(capacityErr, &coded) && coded.Class == "rate_limited" {
				// The guarded capacity snapshot observed that another Run already
				// used the last slot. No write has occurred, so release the candidate.
				return nil
			}
			return capacityErr
		}
		startEvent := map[string]any{
			"attempt": v.Run.Attempt, "recovered": old.Run.Status == "running", "retry_resume": resumingRetry,
			"model_resume": recoveringSettledModelAttempt, "draft_reset": !preserveAttempt,
		}
		atomicRun, atomicApplied, atomicSupported, atomicErr := s.claimQueuedConversationAtomically(ctx, tx, turn, v, old, startEvent, now)
		if atomicErr != nil {
			return atomicErr
		}
		if atomicSupported {
			if !atomicApplied {
				return nil
			}
			v = atomicRun
		} else {
			if eventErr := s.event(ctx, tx, &v, "run.started", startEvent); eventErr != nil {
				return eventErr
			}
			if saveErr := s.saveClaimedRun(ctx, tx, v, old); saveErr != nil {
				return saveErr
			}
			if schedulerErr := s.readyQueue.advanceTurns(ctx, tx, turn, agentRunKindConversation, runtimeID, conversationRunTenantKey(v.Authority), conversationOwner(v.Authority), now); schedulerErr != nil {
				return schedulerErr
			}
		}
		claim = agentpersistence.ConversationClaim{Authority: v.Authority, Run: v.Run, Owner: owner, Fence: v.Fence, ExpiresAt: time.UnixMilli(v.Expires), TraceContext: append(json.RawMessage(nil), v.TraceContext...), EligibleAt: v.EligibleAt}
		found = true
		return nil
	})
	return claim, found, err
}
func (s *ConversationStore) claimed(ctx context.Context, tx *sql.Tx, claim agentpersistence.ConversationClaim) (conversationRunRow, error) {
	v, err := s.runRow(ctx, tx, claim.Run.ConversationID, claim.Run.ID, claim.Authority)
	if err != nil {
		return v, err
	}
	return s.validateClaimed(ctx, tx, claim, v)
}

func (s *ConversationStore) lockedClaimed(ctx context.Context, tx *sql.Tx, claim agentpersistence.ConversationClaim) (conversationRunRow, error) {
	v, err := s.claimedRunRow(ctx, tx, claim.Run.ConversationID, claim.Run.ID, claim.Authority)
	if err != nil {
		return v, err
	}
	return s.validateClaimed(ctx, tx, claim, v)
}

func (s *ConversationStore) validateClaimed(ctx context.Context, tx *sql.Tx, claim agentpersistence.ConversationClaim, v conversationRunRow) (conversationRunRow, error) {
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
	return retryConversationHeartbeat(ctx, s.store.IsTransientError, func() (bool, error) {
		return s.heartbeatOnce(ctx, claim, ttl)
	})
}

func (s *ConversationStore) heartbeatOnce(ctx context.Context, claim agentpersistence.ConversationClaim, ttl time.Duration) (bool, error) {
	now := time.Now().UTC()
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).Set("lease_expires_at", now.Add(ttl).UnixMilli()).Where(query.And(conversationRunScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID), query.Equal("status", "running"), query.Equal("lease_owner", claim.Owner), query.Equal("fencing_token", claim.Fence), query.GreaterThan("lease_expires_at", now.UnixMilli()))).Build()
	if err != nil {
		return false, err
	}
	result, err := s.store.Database().ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 {
		return n == 1, err
	}
	// A terminal or waiting projection clears the product lease in the same
	// transaction that commits the Run outcome. The heartbeat can race that
	// commit before its guard is stopped. Treat the same, non-superseded fence
	// as a graceful release; a cancellation/takeover rotates the fence and must
	// still report a lost lease.
	current, readErr := s.runRow(ctx, s.store.Database(), claim.Run.ConversationID, claim.Run.ID, claim.Authority)
	if errors.Is(readErr, sql.ErrNoRows) {
		return false, nil
	}
	if readErr != nil {
		return false, fmt.Errorf("inspect Conversation Run after heartbeat miss: %w", readErr)
	}
	gracefullyReleased := current.Fence == claim.Fence && current.Owner == "" && (current.Run.Terminal() || current.Run.Waiting())
	return gracefullyReleased, nil
}

// The production heartbeat runs at LeaseTTL/3 and PostgreSQL lock_timeout is
// 5s. Two attempts tolerate one row-lock timeout while staying well inside the
// remaining lease window; a longer retry loop could renew an already expired
// fence with a stale client-side timestamp.
const conversationHeartbeatMaxTransientAttempts = 2

func retryConversationHeartbeat(ctx context.Context, isTransient func(error) bool, heartbeat func() (bool, error)) (bool, error) {
	if ctx == nil || isTransient == nil || heartbeat == nil {
		return false, fmt.Errorf("Conversation heartbeat retry is invalid")
	}
	var lastErr error
	for attempt := 0; attempt < conversationHeartbeatMaxTransientAttempts; attempt++ {
		retained, err := heartbeat()
		if err == nil {
			return retained, nil
		}
		if !isTransient(err) {
			return false, err
		}
		lastErr = err
		timer := time.NewTimer(time.Duration(1<<attempt) * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return false, fmt.Errorf("Conversation heartbeat retry cancelled: %w", errors.Join(ctx.Err(), lastErr))
		case <-timer.C:
		}
	}
	return false, fmt.Errorf("Conversation heartbeat transient retry exhausted after %d attempts: %w", conversationHeartbeatMaxTransientAttempts, lastErr)
}

// DeferConversationRunRetry releases the worker lease after the Kernel has
// durably scheduled retry_at. The product Run remains running and keeps the
// same attempt coordinate; a due claim only rotates the fence and resumes the
// scheduled Kernel attempt instead of manufacturing a crash-recovery attempt.
func (s *ConversationStore) DeferConversationRunRetry(ctx context.Context, claim agentpersistence.ConversationClaim, readyAt time.Time) error {
	readyAt = readyAt.UTC()
	if readyAt.IsZero() || readyAt.UnixMilli() <= 0 || claim.Run.ID == "" || claim.Run.ConversationID == "" || claim.Owner == "" || claim.Fence <= 0 {
		return conversationError("bad_request", "retry_schedule_invalid")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).
			Set("lease_owner", "").Set("lease_expires_at", 0).Set("kernel_lease_owner", "").
			Where(query.And(
				conversationRunScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID),
				query.Equal("status", "running"), query.Equal("lease_owner", claim.Owner), query.Equal("fencing_token", claim.Fence),
				query.GreaterThan("lease_expires_at", now.UnixMilli()), query.Equal("kernel_status", string(harness.RunStateRetryScheduled)),
				query.Equal("ready_at", readyAt.UnixMilli()), query.Equal("kernel_retry_at", readyAt.UnixMilli()),
			)).Build()
		if err != nil {
			return fmt.Errorf("build Conversation retry lease release: %w", err)
		}
		result, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return fmt.Errorf("release Conversation retry lease: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("inspect Conversation retry lease release: %w", err)
		}
		if affected != 1 {
			return conversationError("conflict", "lease_lost")
		}
		candidate := conversationReadyCandidate{
			scopeKey: conversationRunScopeKey(claim.Authority, claim.Run.ConversationID), runID: claim.Run.ID, conversationID: claim.Run.ConversationID,
			runtimeID: claim.Authority.RuntimeID, tenantID: conversationRunTenantKey(claim.Authority), ownerKey: conversationOwner(claim.Authority),
		}
		return s.persistConversationReadyQueue(ctx, tx, candidate, readyAt.UnixMilli(), claim.Run.CreatedAt.UnixMilli(), now.UnixMilli())
	})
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

func (s *ConversationStore) AppendConversationRunProgressBatch(ctx context.Context, claim agentpersistence.ConversationClaim, items []dataaccess.ConversationRunProgressAppend) error {
	if len(items) == 0 || len(items) > dataaccess.ConversationRunProgressBatchLimit {
		return conversationError("bad_request", "run_progress_batch_invalid")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		old, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return fmt.Errorf("load claimed Conversation Run for progress batch: %w", err)
		}
		updated := old
		if err = s.appendConversationRunProgressEvents(ctx, tx, &updated, items); err != nil {
			return err
		}
		if err = s.saveRun(ctx, tx, updated, old); err != nil {
			return fmt.Errorf("save Conversation Run progress batch: %w", err)
		}
		return nil
	})
}

// appendConversationRunProgressEvents validates every transition against the
// same in-memory projection before issuing one multi-row INSERT. No item calls
// AppendEvent, and saveRun performs the single fenced Run CAS for the batch.
func (s *ConversationStore) appendConversationRunProgressEvents(ctx context.Context, tx *sql.Tx, row *conversationRunRow, items []dataaccess.ConversationRunProgressAppend) error {
	columns := []string{"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "created_at", "payload_json"}
	columns = append(columns, conversationCompactionProjectionColumns...)
	insert := query.NewInsertBuilder(s.store.Renderer(), conversationItemTable).Columns(columns...)
	for index, item := range items {
		data := map[string]any{
			"attempt": item.Attempt, "progress_key": item.ProgressKey, "status": item.Status,
			"detail": item.Detail, "call_id": item.CallID, "updated_at": item.UpdatedAt.UTC(),
		}
		if err := projectConversationExecutionEvent(&row.Run, "run.progress", data); err != nil {
			return fmt.Errorf("project Conversation Run progress item %d: %w", index, err)
		}
		createdAt := time.Now().UTC()
		row.EventSeq++
		row.Run.LastEventSeq, row.Run.UpdatedAt = row.EventSeq, createdAt
		event := agentsdk.ConversationEvent{RunID: row.Run.ID, Seq: row.EventSeq, Type: "run.progress", Data: data, CreatedAt: createdAt}
		itemKey := conversationRunEventItemKey(row.Run.ID, event.Seq)
		values := []any{conversationOwner(row.Authority), row.Run.ConversationID, conversationItemRunEvent, itemKey, itemKey, row.Run.ID, event.Seq, createdAt.UnixMilli(), conversationJSONParam(event)}
		values = append(values, (conversationCompactionProjection{}).values()...)
		insert.Values(values...)
	}
	statement, arguments, err := insert.Build()
	if err != nil {
		return fmt.Errorf("build Conversation Run progress batch insert: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, arguments...); err != nil {
		return fmt.Errorf("insert Conversation Run progress batch: %w", err)
	}
	return nil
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
		return s.saveRunProjection(ctx, tx, v, old)
	})
}
func (s *ConversationStore) Finish(ctx context.Context, claim agentpersistence.ConversationClaim, result agentsdk.ConversationModelResult, code string) error {
	if s == nil || s.harnessCommits == nil {
		return errors.New("conversation Harness commit store is unavailable")
	}
	current, err := s.runRow(ctx, s.store.Database(), claim.Run.ConversationID, claim.Run.ID, claim.Authority)
	if err != nil {
		return err
	}
	if current.Run.Status != "running" || current.Owner != claim.Owner || current.Fence != claim.Fence || current.Expires <= time.Now().UnixMilli() {
		return conversationError("conflict", "lease_lost")
	}
	stores, err := harnessports.NewRunStores(s, s)
	if err != nil {
		return fmt.Errorf("compile Conversation Harness Stores: %w", err)
	}
	runtime, err := execution.NewRunRuntime(harness.NewStateMachineKernel(), stores, execution.WallClock{})
	if err != nil {
		return fmt.Errorf("initialize conversation Run Runtime: %w", err)
	}
	session, err := runtime.Open(ctx, execution.RunLease{
		Namespace: enterpriseconversation.RunNamespace,
		ScopeKey:  enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID),
		RunID:     harness.RunID(claim.Run.ID),
		Fence:     harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence},
	})
	if err != nil {
		if errors.Is(err, harness.ErrFenceRejected) {
			return conversationError("conflict", "lease_lost")
		}
		return fmt.Errorf("open conversation Run for terminal commit: %w", err)
	}
	if session.State().Status() == harness.RunStateQueued {
		if _, err = session.Start(ctx, execution.DecisionParticipants{}); err != nil {
			return fmt.Errorf("start conversation Run before terminal commit: %w", err)
		}
	}
	if session.State().Status() != harness.RunStateRunning {
		return fmt.Errorf("conversation Run Kernel state %q cannot finish", session.State().Status())
	}
	projection := enterpriseconversation.TerminalProjection{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
		LeaseOwner: claim.Owner, Fence: claim.Fence, Result: result, ErrorCode: strings.TrimSpace(code),
	}
	if !projection.Valid() {
		return fmt.Errorf("conversation terminal projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.TerminalProjectionContract, 1, projection)
	if err != nil {
		return fmt.Errorf("freeze conversation terminal projection: %w", err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterpriseconversation.TerminalProjectionHandlerKey, IdempotencyKey: enterpriseconversation.TerminalProjectionIdempotencyKey(claim.Run.ID), Payload: payload,
	}}}
	code = strings.TrimSpace(code)
	if code == "" {
		if _, err = session.Complete(ctx, participants); err != nil {
			return fmt.Errorf("complete conversation Run: %w", err)
		}
		return nil
	}
	failureClass := enterpriseconversation.NewFailureClassifier().Classify(nil, code)
	failure, err := harness.NewEffectFailure(failureClass, code)
	if err != nil {
		return fmt.Errorf("compile conversation terminal failure: %w", err)
	}
	switch failureClass {
	case harness.FailureClassCanceled:
		cancellation := session.State().Cancellation()
		if cancellation == nil {
			classifier := enterpriseconversation.NewFailureClassifier()
			requestedAt := max(time.Now().UTC().UnixMilli(), session.State().UpdatedAtUnixMilli())
			value, cancellationErr := harness.NewCancellationCause(classifier.CancellationKind(failureClass, code), requestedAt)
			if cancellationErr != nil {
				return fmt.Errorf("compile conversation cancellation origin: %w", cancellationErr)
			}
			cancellation = &value
		}
		_, err = session.Cancel(ctx, failure, *cancellation, participants)
	case harness.FailureClassDeadline:
		cancellation := session.State().Cancellation()
		if cancellation == nil {
			requestedAt := max(time.Now().UTC().UnixMilli(), session.State().UpdatedAtUnixMilli())
			value, cancellationErr := harness.NewCancellationCause(harness.CancellationKindTimeout, requestedAt)
			if cancellationErr != nil {
				return fmt.Errorf("compile conversation timeout origin: %w", cancellationErr)
			}
			cancellation = &value
		}
		_, err = session.Timeout(ctx, failure, *cancellation, participants)
	default:
		_, err = session.Fail(ctx, failure, participants)
	}
	if err != nil {
		return fmt.Errorf("commit failed conversation Run: %w", err)
	}
	return nil
}

func (s *ConversationStore) finishConversationRun(ctx context.Context, tx *sql.Tx, claim agentpersistence.ConversationClaim, result agentsdk.ConversationModelResult, code string) error {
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
	if enterpriseconversation.NewFailureClassifier().Classify(nil, code) == harness.FailureClassCanceled {
		v.Run.Status = "cancelled"
	}
	if code == "" {
		if old.Run.DraftBytes > 0 && old.Run.DraftText != result.Content {
			return conversationError("conflict", "draft_mismatch")
		}
		v.Run.Status = "completed"
		step := conversationResultMessageStep(v.Run, result.Content)
		generation := conversationMessageGeneration(v, step)
		generation.Status = "completed"
		m, messageErr := s.generatedMessageWithConversation(ctx, tx, &v, generation, result.Content, &c)
		if messageErr != nil {
			return messageErr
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
}
func (s *ConversationStore) Cancel(ctx context.Context, id, runID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	row, err := s.runRow(ctx, s.store.Database(), id, runID, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if row.Run.Terminal() {
		return row.Run, nil
	}
	return s.commitRunCancellation(ctx, row, a)
}
func (s *ConversationStore) Resume(ctx context.Context, id, runID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	row, err := s.runRow(ctx, s.store.Database(), id, runID, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if row.Run.Status == "needs_reconciliation" {
		return s.commitInteractionLifecycleTransition(ctx, row, a, true)
	}
	if row.Run.Terminal() && row.Run.Status != "failed" {
		return agentsdk.ConversationRun{}, conversationError("conflict", "terminal_run_immutable")
	}
	return s.transition(ctx, id, runID, a, true)
}

func (s *ConversationStore) commitRunCancellation(ctx context.Context, row conversationRunRow, actor agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	scopeKey := enterpriseconversation.RunScopeKey(row.Authority, row.Run.ConversationID)
	committed, found, err := s.LoadCommittedState(ctx, enterpriseconversation.RunNamespace, scopeKey, harness.RunID(row.Run.ID))
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if !found || committed.State.Status().Terminal() {
		return agentsdk.ConversationRun{}, conversationError("conflict", "run_kernel_state_changed")
	}
	projection := enterpriseconversation.RunCancelProjection{
		Authority: row.Authority, ConversationID: row.Run.ConversationID, RunID: row.Run.ID, Actor: actor,
	}
	if !projection.Valid() {
		return agentsdk.ConversationRun{}, conversationError("bad_request", "run_cancel_projection_invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.RunCancelProjectionContract, 1, projection)
	if err != nil {
		return agentsdk.ConversationRun{}, fmt.Errorf("freeze conversation Run cancellation projection: %w", err)
	}
	failure, err := harness.NewEffectFailure(harness.FailureClassCanceled, "run_cancelled")
	if err != nil {
		return agentsdk.ConversationRun{}, fmt.Errorf("compile conversation Run cancellation: %w", err)
	}
	now := max(time.Now().UTC().UnixMilli(), committed.State.UpdatedAtUnixMilli())
	cancellation := committed.State.Cancellation()
	if cancellation == nil {
		value, cancellationErr := harness.NewCancellationCause(harness.CancellationKindUserRequest, now)
		if cancellationErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("compile conversation Run cancellation origin: %w", cancellationErr)
		}
		cancellation = &value
	} else if committed.State.Failure() == nil || !committed.State.Failure().Equal(failure) || cancellation.Kind() != harness.CancellationKindUserRequest {
		return agentsdk.ConversationRun{}, conversationError("conflict", "run_cancellation_cause_changed")
	}
	kernel := harness.NewStateMachineKernel()
	decision, err := kernel.Advance(committed.State, harness.CancelSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: now, Cause: failure, Cancellation: *cancellation})
	if errors.Is(err, harness.ErrEffectUnsettled) && committed.State.Cancellation() == nil {
		requestDecision, requestErr := kernel.Advance(committed.State, harness.RequestCancellationSignal{
			Sequence: committed.State.Sequence() + 1, OccurredAt: now, Cause: failure, Cancellation: *cancellation,
		})
		if requestErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("decide conversation Run cancellation request: %w", requestErr)
		}
		if _, requestErr = s.CommitDecision(ctx, harness.CommitRequest{
			RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: scopeKey, ExpectedRevision: committed.Revision, Fence: committed.Fence,
			Decision: requestDecision,
		}); requestErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("persist conversation Run cancellation request: %w", requestErr)
		}
		return agentsdk.ConversationRun{}, harness.ErrEffectUnsettled
	}
	if err != nil {
		return agentsdk.ConversationRun{}, fmt.Errorf("decide conversation Run cancellation: %w", err)
	}
	_, err = s.CommitDecision(ctx, harness.CommitRequest{
		RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: scopeKey, ExpectedRevision: committed.Revision, Fence: committed.Fence,
		Decision: decision, Projections: []harness.ProjectionMutation{{
			HandlerKey:     enterpriseconversation.RunLifecycleProjectionHandlerKey,
			IdempotencyKey: row.Run.ID + ":run:cancel:" + string(payload.Digest()), Payload: payload,
		}},
	})
	if err != nil {
		return agentsdk.ConversationRun{}, fmt.Errorf("commit conversation Run cancellation: %w", err)
	}
	return s.Run(ctx, row.Run.ConversationID, row.Run.ID, actor)
}

func (s *ConversationStore) commitInteractionLifecycleTransition(ctx context.Context, row conversationRunRow, actor agentsdk.ConversationAuthority, resume bool) (agentsdk.ConversationRun, error) {
	scopeKey := enterpriseconversation.RunScopeKey(row.Authority, row.Run.ConversationID)
	committed, found, err := s.LoadCommittedState(ctx, enterpriseconversation.RunNamespace, scopeKey, harness.RunID(row.Run.ID))
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if !found || resume && (committed.State.Status() != harness.RunStateWaiting || committed.State.Wait() != harness.WaitStateReconciliation) || !resume && committed.State.Status().Terminal() {
		return agentsdk.ConversationRun{}, conversationError("conflict", "interaction_kernel_state_changed")
	}
	now := max(time.Now().UTC().UnixMilli(), committed.State.UpdatedAtUnixMilli())
	var decision harness.Decision
	var mutation harness.ProjectionMutation
	if resume {
		projection := enterpriseconversation.InteractionResumeProjection{
			Scope: enterpriseconversation.InteractionProjectionScope{Authority: row.Authority, ConversationID: row.Run.ConversationID, RunID: row.Run.ID}, Actor: actor,
		}
		payload, freezeErr := harness.FreezeInputSnapshot(enterpriseconversation.InteractionResumeProjectionContract, 1, projection)
		if freezeErr != nil {
			return agentsdk.ConversationRun{}, freezeErr
		}
		decision, err = harness.NewStateMachineKernel().Advance(committed.State, harness.ResumeSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: now, Reason: harness.WaitStateReconciliation})
		mutation = harness.ProjectionMutation{HandlerKey: enterpriseconversation.InteractionProjectionHandlerKey, IdempotencyKey: row.Run.ID + ":interaction:resume:" + string(payload.Digest()), Payload: payload}
	} else {
		projection := enterpriseconversation.InteractionCancelProjection{
			Scope: enterpriseconversation.InteractionProjectionScope{Authority: row.Authority, ConversationID: row.Run.ConversationID, RunID: row.Run.ID}, Actor: actor,
		}
		payload, freezeErr := harness.FreezeInputSnapshot(enterpriseconversation.InteractionCancelProjectionContract, 1, projection)
		if freezeErr != nil {
			return agentsdk.ConversationRun{}, freezeErr
		}
		failure, failureErr := harness.NewEffectFailure(harness.FailureClassCanceled, "run_cancelled")
		if failureErr != nil {
			return agentsdk.ConversationRun{}, failureErr
		}
		cancellation, cancellationErr := harness.NewCancellationCause(harness.CancellationKindUserRequest, now)
		if cancellationErr != nil {
			return agentsdk.ConversationRun{}, cancellationErr
		}
		decision, err = harness.NewStateMachineKernel().Advance(committed.State, harness.CancelSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: now, Cause: failure, Cancellation: cancellation})
		mutation = harness.ProjectionMutation{HandlerKey: enterpriseconversation.InteractionProjectionHandlerKey, IdempotencyKey: row.Run.ID + ":interaction:cancel:" + string(payload.Digest()), Payload: payload}
	}
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	_, err = s.CommitDecision(ctx, harness.CommitRequest{
		RunNamespace: enterpriseconversation.RunNamespace, ScopeKey: scopeKey, ExpectedRevision: committed.Revision, Fence: committed.Fence,
		Decision: decision, Projections: []harness.ProjectionMutation{mutation},
	})
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	return s.Run(ctx, row.Run.ConversationID, row.Run.ID, actor)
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
		if v.Run.Terminal() && v.Run.Status != "failed" {
			return out, conversationError("conflict", "terminal_run_immutable")
		}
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
	for rows.Next() {
		var raw []byte
		var e agentsdk.ConversationEvent
		if err = rows.Scan(&raw); err != nil {
			return out, errorsJoinClose(err, rows)
		}
		if err = unmarshalDurableJSON(raw, &e); err != nil {
			return out, errorsJoinClose(err, rows)
		}
		out.Items = append(out.Items, e)
		out.NextSeq = e.Seq
	}
	if err = rows.Err(); err != nil {
		return out, errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return out, err
	}
	out.Terminal = row.Run.Terminal() && out.NextSeq >= row.EventSeq
	return out, nil
}

var _ agentpersistence.ConversationRepository = (*ConversationStore)(nil)
