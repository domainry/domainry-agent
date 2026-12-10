package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	"github.com/domainry/domainry-foundation/entityid"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
	"github.com/domainry/domainry-orm/query"
)

type ConversationStore struct {
	store            *Store
	readyQueue       *runReadyQueueScheduler
	harnessCommits   *HarnessCommitStore
	harnessCommitErr error

	artifactStore   sharedartifact.ManagedStore
	artifactContent sharedartifact.ContentStore
	artifactWriter  sharedartifact.ContentWriter

	capacityMu         sync.RWMutex
	capacityConfigured bool
	capacityLimits     agentsdk.ConversationExecutionLimits
}

func NewConversationStore(s *Store) *ConversationStore {
	value := &ConversationStore{store: s}
	if s != nil {
		value.readyQueue = &runReadyQueueScheduler{store: s}
		value.artifactStore, value.artifactContent, value.artifactWriter = s.artifactStore, s.artifactContent, s.artifactWriter
	}
	return value
}

// BindHarnessProjectionHandlers is a startup-only Assembly boundary. The SQL
// store never guesses which Enterprise projectors exist: Assembly compiles the
// complete registry and binds it before workers or services become visible.
func (s *ConversationStore) BindHarnessProjectionHandlers(handlers ...HarnessProjectionHandler) error {
	if s == nil || s.store == nil {
		return errors.New("conversation store is unavailable")
	}
	if s.harnessCommits != nil || s.harnessCommitErr != nil {
		return errors.New("conversation Harness projection registry is already bound")
	}
	commits, err := NewHarnessCommitStore(s.store, handlers...)
	if err != nil {
		s.harnessCommitErr = err
		return fmt.Errorf("bind conversation Harness projection registry: %w", err)
	}
	s.harnessCommits = commits
	return nil
}

// BindArtifactPersistence supplies the deployment-owned shared Artifact
// kernel. Generated files and attachments fail closed until all ports are
// present; Agent does not fall back to an owner-private metadata table.
func (s *ConversationStore) BindArtifactPersistence(store sharedartifact.ManagedStore, content sharedartifact.ContentStore, writer sharedartifact.ContentWriter) error {
	if store == nil || content == nil || writer == nil {
		return errors.New("shared Agent artifact persistence is incomplete")
	}
	s.artifactStore, s.artifactContent, s.artifactWriter = store, content, writer
	if s.store != nil {
		s.store.artifactStore, s.store.artifactContent, s.store.artifactWriter = store, content, writer
	}
	return nil
}

func (s *ConversationStore) Ready(ctx context.Context) error {
	if s == nil || s.store == nil {
		return errors.New("conversation store is unavailable")
	}
	if s.harnessCommits == nil {
		return errors.New("conversation Harness projection registry is not bound")
	}
	if s.harnessCommitErr != nil {
		return fmt.Errorf("initialize conversation Harness commit store: %w", s.harnessCommitErr)
	}
	for _, table := range []string{"_agent_conversations", conversationItemTable, "_agent_user_memories", conversationRunStepTable, conversationStepInputTable, conversationContextFragmentTable, conversationContextParentTable, conversationToolCatalogTable, conversationToolCallTable, conversationStepSourceTable, conversationForkTable, interactionTable, conversationTaskTable, conversationPeerLinkTable, conversationAgentMessageTable, conversationDelegationSubjectTable, conversationSourceReleaseTable} {
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), table).Columns("owner_key").Limit(1).Build()
		if err != nil {
			return err
		}
		var owner string
		err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns("run_kind").Limit(1).Build()
	if err != nil {
		return err
	}
	var runKind string
	if err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&runKind); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationWorkBudgetTable).Columns("runtime_id").Limit(1).Build()
	if err != nil {
		return err
	}
	var runtimeID string
	if err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&runtimeID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, table := range []string{conversationWorkReservationTable, conversationWorkAllocationTable, conversationWorkToolFingerprintTable} {
		q, args, err = query.NewSelectBuilder(s.store.Renderer(), table).Columns("runtime_id").Limit(1).Build()
		if err != nil {
			return err
		}
		if err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&runtimeID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

type conversationDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

var conversationProjectionColumns = []string{
	"conversation_id", "request_hash", "binding_kind", "binding_key",
	"runtime_id", "authority_tenant_id", "user_id", "delegation_id", "agent_id",
	"fork_conversation_id", "fork_run_id", "fork_boundary_event_seq", "fork_created_at",
	"title", "title_origin", "title_status", "memory_enabled", "memory_preference_mode", "memory_retrieval_mode", "memory_project_only", "memory_project_id",
	"created_at", "updated_at", "archived", "revision", "last_seq", "active_run_id", "summary_id",
}

var conversationInsertColumns = []string{
	"owner_key", "conversation_id", "client_id", "request_hash", "binding_kind", "binding_key", "binding_hash",
	"runtime_id", "authority_tenant_id", "user_id", "delegation_id", "agent_id",
	"fork_conversation_id", "fork_run_id", "fork_boundary_event_seq", "fork_created_at",
	"title", "search_title", "title_origin", "title_status", "memory_enabled",
	"memory_preference_mode", "memory_retrieval_mode", "memory_project_only", "memory_project_id",
	"created_at", "updated_at", "archived", "revision", "last_seq", "active_run_id", "summary_id",
}

type conversationRowScanner interface {
	Scan(...any) error
}

func scanConversationProjection(scanner conversationRowScanner, leading ...any) (agentsdk.Conversation, string, error) {
	var conversation agentsdk.Conversation
	var conversationID, requestHash, bindingKind, bindingKey string
	var runtimeID, tenantID, userID, delegationID, agentID string
	var forkConversationID, forkRunID, title, titleOrigin, titleStatus string
	var memoryPreferenceMode, memoryRetrievalMode, memoryProjectID, activeRunID, summaryID string
	var forkBoundaryEventSeq, forkCreatedAt, createdAt, updatedAt, archived, revision, lastSeq int64
	var memoryEnabled, memoryProjectOnly bool
	destinations := append(append([]any(nil), leading...),
		&conversationID, &requestHash, &bindingKind, &bindingKey,
		&runtimeID, &tenantID, &userID, &delegationID, &agentID,
		&forkConversationID, &forkRunID, &forkBoundaryEventSeq, &forkCreatedAt,
		&title, &titleOrigin, &titleStatus, &memoryEnabled, &memoryPreferenceMode, &memoryRetrievalMode, &memoryProjectOnly, &memoryProjectID,
		&createdAt, &updatedAt, &archived, &revision, &lastSeq, &activeRunID, &summaryID,
	)
	if err := scanner.Scan(destinations...); err != nil {
		return conversation, "", err
	}
	if conversationID == "" || runtimeID == "" || tenantID == "" || userID == "" || revision < 1 || createdAt <= 0 || updatedAt < createdAt || lastSeq < 0 || archived < 0 || archived > 1 {
		return agentsdk.Conversation{}, "", conversationError("conflict", "conversation_projection_drift")
	}
	if (bindingKind == "") != (bindingKey == "") || forkConversationID == "" && (forkRunID != "" || forkBoundaryEventSeq != 0 || forkCreatedAt != 0) || forkConversationID != "" && (forkRunID == "" || forkBoundaryEventSeq < 1 || forkCreatedAt <= 0) {
		return agentsdk.Conversation{}, "", conversationError("conflict", "conversation_projection_drift")
	}
	conversation = agentsdk.Conversation{
		ID: conversationID, DelegationID: delegationID, AgentID: agentID, Title: title, TitleOrigin: titleOrigin, TitleStatus: titleStatus,
		RuntimeID: runtimeID, TenantID: tenantID, UserID: userID, Archived: archived == 1, MemoryEnabled: memoryEnabled,
		MemoryPreference: agentsdk.AgentMemoryPreference{Mode: memoryPreferenceMode, RetrievalMode: memoryRetrievalMode, ProjectOnly: memoryProjectOnly, ProjectID: memoryProjectID},
		LastSeq:          lastSeq, ActiveRunID: activeRunID, SummaryID: summaryID, Revision: revision,
		CreatedAt: time.UnixMilli(createdAt).UTC(), UpdatedAt: time.UnixMilli(updatedAt).UTC(),
	}
	if bindingKind != "" {
		conversation.Binding = &agentsdk.ConversationProductBinding{Kind: bindingKind, Key: bindingKey}
	}
	if forkConversationID != "" {
		conversation.Fork = &agentsdk.ConversationForkOrigin{ConversationID: forkConversationID, RunID: forkRunID, BoundaryEventSeq: forkBoundaryEventSeq, CreatedAt: time.UnixMilli(forkCreatedAt).UTC()}
	}
	return conversation, requestHash, nil
}

func conversationForkProjection(c agentsdk.Conversation) (string, string, int64, int64) {
	if c.Fork == nil {
		return "", "", 0, 0
	}
	return c.Fork.ConversationID, c.Fork.RunID, c.Fork.BoundaryEventSeq, c.Fork.CreatedAt.UnixMilli()
}

func conversationBindingProjection(c agentsdk.Conversation) (string, string) {
	if c.Binding == nil {
		return "", ""
	}
	return c.Binding.Kind, c.Binding.Key
}

func setConversationInsertProjection(builder *query.InsertBuilder, owner, clientID, requestHash, bindingHash string, c agentsdk.Conversation) *query.InsertBuilder {
	return builder.Columns(conversationInsertColumns...).Values(conversationInsertProjectionValues(owner, clientID, requestHash, bindingHash, c)...)
}

func conversationInsertProjectionValues(owner, clientID, requestHash, bindingHash string, c agentsdk.Conversation) []any {
	bindingKind, bindingKey := conversationBindingProjection(c)
	forkConversationID, forkRunID, forkBoundaryEventSeq, forkCreatedAt := conversationForkProjection(c)
	return []any{
		owner, c.ID, clientID, requestHash, bindingKind, bindingKey, bindingHash,
		c.RuntimeID, c.TenantID, c.UserID, c.DelegationID, c.AgentID,
		forkConversationID, forkRunID, forkBoundaryEventSeq, forkCreatedAt,
		c.Title, strings.ToLower(c.Title), c.TitleOrigin, c.TitleStatus, c.MemoryEnabled,
		c.MemoryPreference.Mode, c.MemoryPreference.RetrievalMode, c.MemoryPreference.ProjectOnly, c.MemoryPreference.ProjectID,
		c.CreatedAt.UnixMilli(), c.UpdatedAt.UnixMilli(), boolNumber(c.Archived), c.Revision, c.LastSeq, c.ActiveRunID, c.SummaryID,
	}
}

func readConversationProjection(ctx context.Context, db conversationDB, renderer modulehost.Dialect, predicate query.Predicate) (agentsdk.Conversation, string, error) {
	statement, args, err := query.NewSelectBuilder(renderer, "_agent_conversations").Columns(conversationProjectionColumns...).Where(predicate).Build()
	if err != nil {
		return agentsdk.Conversation{}, "", err
	}
	return scanConversationProjection(db.QueryRowContext(ctx, statement, args...))
}

func conversationID(prefix string) string {
	value, err := entityid.New(strings.TrimSuffix(prefix, "_"))
	if err != nil {
		panic(err)
	}
	return value
}
func derivedConversationID(namespace string, parts ...string) (string, error) {
	return entityid.Derive("conv", namespace, parts...)
}
func conversationBytesHash(value []byte) string {
	h := sha256.Sum256(value)
	return hex.EncodeToString(h[:])
}

func conversationStringHash(value string) string {
	return conversationBytesHash([]byte(value))
}

func conversationJSONStringHash(value string) (string, error) {
	digest, err := enterpriseconversation.JSONStringDigest(value)
	if err != nil {
		return "", err
	}
	return string(digest), nil
}

// conversationStringsHash uses an unambiguous length-prefixed encoding. It is
// infallible for strings and avoids routing known scalar identities through a
// generic JSON encoder that can fail.
func conversationStringsHash(parts ...string) string {
	encoded := make([]byte, 0, len(parts)*16)
	for _, part := range parts {
		encoded = strconv.AppendInt(encoded, int64(len(part)), 10)
		encoded = append(encoded, ':')
		encoded = append(encoded, part...)
	}
	return conversationBytesHash(encoded)
}

func conversationInt64Hash(value int64) string {
	return conversationBytesHash(strconv.AppendInt(nil, value, 10))
}

func conversationValueHash(value any) (string, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode Conversation hash input: %w", err)
	}
	return conversationBytesHash(payload), nil
}

func conversationValuesEqual(left, right any) (bool, error) {
	leftPayload, err := marshalDurableJSON(left)
	if err != nil {
		return false, fmt.Errorf("encode left Conversation comparison value: %w", err)
	}
	rightPayload, err := marshalDurableJSON(right)
	if err != nil {
		return false, fmt.Errorf("encode right Conversation comparison value: %w", err)
	}
	return bytes.Equal(leftPayload, rightPayload), nil
}

type conversationJSONParameter struct{ value any }

func (parameter conversationJSONParameter) Value() (driver.Value, error) {
	payload, err := marshalDurableJSON(parameter.value)
	if err != nil {
		return nil, fmt.Errorf("encode durable Conversation JSON parameter: %w", err)
	}
	return payload, nil
}

// conversationJSONParam defers encoding to database/sql so a marshal failure
// aborts the statement/transaction instead of being replaced by an empty
// payload. Callers that need bytes outside SQL must encode explicitly and
// return the error with their own operation context.
func conversationJSONParam(value any) driver.Valuer {
	return conversationJSONParameter{value: value}
}
func conversationAPIJSON(value any) ([]byte, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode Conversation API JSON: %w", err)
	}
	return payload, nil
}
func conversationError(class agentsdk.ErrorClass, code string) error {
	return &agentsdk.Error{Class: class, Code: "agent.conversation." + code}
}
func conversationAuthority(a agentsdk.ConversationAuthority) error {
	if !a.Known || strings.TrimSpace(a.RuntimeID) == "" || strings.TrimSpace(a.TenantID) == "" || strings.TrimSpace(a.UserID) == "" || len(a.RuntimeID) > 255 || len(a.TenantID) > 255 || len(a.UserID) > 255 {
		return conversationError("forbidden", "principal_required")
	}
	return nil
}
func conversationOwner(a agentsdk.ConversationAuthority) string {
	return conversationStringsHash(a.RuntimeID, a.TenantID, a.UserID)
}
func conversationScope(a agentsdk.ConversationAuthority, id string) query.Predicate {
	return query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("conversation_id", id))
}
func conversationLimit(n int) int {
	if n <= 0 {
		return 50
	}
	if n > 100 {
		return 100
	}
	return n
}
func conversationExec(ctx context.Context, db conversationDB, statement string, args []any, err error) error {
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, statement, args...)
	return err
}
func conversationCAS(ctx context.Context, db conversationDB, statement string, args []any, err error) error {
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return conversationError("conflict", "revision_conflict")
	}
	return nil
}
func (s *ConversationStore) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transactionWithIsolation(ctx, sql.LevelSerializable, fn)
}

// claimTransaction uses Read Committed because the Ready Queue clock row is
// the explicit serialization point for claims. Running a transaction that
// waits on that row under Serializable guarantees avoidable 40001 failures:
// its snapshot predates the clock owner it just waited for. Candidate row
// locks plus fenced CAS continue to protect the selected Run.
func (s *ConversationStore) claimTransaction(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transactionWithIsolation(ctx, sql.LevelReadCommitted, fn)
}

// capacityTransaction uses Read Committed because the tenant capacity row is
// the explicit serialization point for capacity-sensitive mutations. After a
// waiter acquires that row it must observe the preceding owner's committed
// queue/running changes. Serializable retains the waiter's older snapshot and
// turns the expected hand-off into an avoidable 40001 retry storm.
func (s *ConversationStore) capacityTransaction(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transactionWithIsolation(ctx, sql.LevelReadCommitted, fn)
}

// claimedRunTransaction uses Read Committed only for mutations protected by a
// claimed Run row lock plus the durable owner/fence CAS. Serializable adds
// index predicate locks across unrelated Runs and makes independent writes
// abort one another without strengthening the per-Run ownership contract.
func (s *ConversationStore) claimedRunTransaction(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transactionWithIsolation(ctx, sql.LevelReadCommitted, fn)
}

func (s *ConversationStore) transactionWithIsolation(ctx context.Context, isolation sql.IsolationLevel, fn func(*sql.Tx) error) error {
	for attempt := 0; ; attempt++ {
		err := s.transactionOnce(ctx, isolation, fn)
		if err == nil || attempt >= 4 || !s.store.IsTransientError(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(5<<attempt) * time.Millisecond):
		}
	}
}

func (s *ConversationStore) transactionOnce(ctx context.Context, isolation sql.IsolationLevel, fn func(*sql.Tx) error) (returnErr error) {
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: isolation})
	if err != nil {
		return fmt.Errorf("begin Conversation transaction: %w", err)
	}
	defer rollbackSQLTransaction(tx, "Conversation transaction", &returnErr)
	if err := fn(tx); err != nil {
		return fmt.Errorf("execute Conversation transaction: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return conversationTransactionCommitError(ctx, err)
	}
	return nil
}

func conversationTransactionCommitError(ctx context.Context, commitErr error) error {
	err := fmt.Errorf("commit Conversation transaction: %w", commitErr)
	if ctx != nil && ctx.Err() != nil {
		return errors.Join(ctx.Err(), err)
	}
	return err
}
func (s *ConversationStore) get(ctx context.Context, db conversationDB, id string, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	if err := conversationAuthority(a); err != nil {
		return agentsdk.Conversation{}, err
	}
	conversation, _, err := readConversationProjection(ctx, db, s.store.Renderer(), conversationScope(a, id))
	if errors.Is(err, sql.ErrNoRows) {
		return agentsdk.Conversation{}, conversationError("not_found", "not_found")
	}
	return conversation, err
}
func (s *ConversationStore) save(ctx context.Context, tx *sql.Tx, c agentsdk.Conversation, expected int64, a agentsdk.ConversationAuthority) error {
	c.Revision = expected + 1
	c.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	bindingKind, bindingKey := conversationBindingProjection(c)
	forkConversationID, forkRunID, forkBoundaryEventSeq, forkCreatedAt := conversationForkProjection(c)
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), "_agent_conversations").
		Set("binding_kind", bindingKind).Set("binding_key", bindingKey).
		Set("runtime_id", c.RuntimeID).Set("authority_tenant_id", c.TenantID).Set("user_id", c.UserID).
		Set("delegation_id", c.DelegationID).Set("agent_id", c.AgentID).
		Set("fork_conversation_id", forkConversationID).Set("fork_run_id", forkRunID).Set("fork_boundary_event_seq", forkBoundaryEventSeq).Set("fork_created_at", forkCreatedAt).
		Set("title", c.Title).Set("search_title", strings.ToLower(c.Title)).Set("title_origin", c.TitleOrigin).Set("title_status", c.TitleStatus).
		Set("memory_enabled", c.MemoryEnabled).Set("memory_preference_mode", c.MemoryPreference.Mode).Set("memory_retrieval_mode", c.MemoryPreference.RetrievalMode).
		Set("memory_project_only", c.MemoryPreference.ProjectOnly).Set("memory_project_id", c.MemoryPreference.ProjectID).
		Set("updated_at", c.UpdatedAt.UnixMilli()).Set("revision", c.Revision).Set("archived", boolNumber(c.Archived)).
		Set("last_seq", c.LastSeq).Set("active_run_id", c.ActiveRunID).Set("summary_id", c.SummaryID).
		Where(query.And(conversationScope(a, c.ID), query.Equal("revision", expected))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}
func boolNumber(v bool) int {
	if v {
		return 1
	}
	return 0
}
func conversationTitleState(title string) (string, string) {
	if title == "" {
		return agentsdk.ConversationTitleOriginUnset, agentsdk.ConversationTitleStatusPending
	}
	return agentsdk.ConversationTitleOriginUser, agentsdk.ConversationTitleStatusReady
}
func (s *ConversationStore) Create(ctx context.Context, in agentsdk.ConversationCreate, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	var c agentsdk.Conversation
	if err := conversationAuthority(a); err != nil {
		return c, err
	}
	if in.ClientID == "" || len(in.ClientID) > 96 {
		return c, conversationError("bad_request", "client_id_required")
	}
	if in.Binding != nil && (!personalMemoryKey(in.Binding.Kind) || !personalMemoryKey(in.Binding.Key)) {
		return c, conversationError("bad_request", "binding_invalid")
	}
	hash, err := conversationValueHash(in)
	if err != nil {
		return c, fmt.Errorf("hash Conversation create request: %w", err)
	}
	lookup := func() (agentsdk.Conversation, error) {
		old, oldHash, err := readConversationProjection(ctx, s.store.Database(), s.store.Renderer(), query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("client_id", in.ClientID)))
		if err != nil {
			return old, err
		}
		if oldHash != hash {
			return old, conversationError("conflict", "idempotency_conflict")
		}
		return old, nil
	}
	if old, err := lookup(); err == nil {
		return old, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return c, err
	}
	bindingKind, bindingKey, bindingHash := "", "", ""
	lookupBinding := func() (agentsdk.Conversation, error) {
		old, _, err := readConversationProjection(ctx, s.store.Database(), s.store.Renderer(), query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("binding_hash", bindingHash)))
		return old, err
	}
	if in.Binding != nil {
		bindingKind, bindingKey = in.Binding.Kind, in.Binding.Key
		bindingHash = conversationStringsHash(bindingKind, bindingKey)
		if old, err := lookupBinding(); err == nil {
			if old.Archived {
				return c, conversationError("conflict", "binding_archived")
			}
			if old.AgentID != in.AgentID || old.MemoryEnabled != in.MemoryEnabled || old.MemoryPreference != in.MemoryPreference {
				return c, conversationError("conflict", "binding_conflict")
			}
			return old, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return c, err
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	titleOrigin, titleStatus := conversationTitleState(in.Title)
	c = agentsdk.Conversation{ID: conversationID("conv_"), AgentID: in.AgentID, Title: in.Title, TitleOrigin: titleOrigin, TitleStatus: titleStatus, RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: a.UserID, MemoryEnabled: in.MemoryEnabled, MemoryPreference: in.MemoryPreference, Revision: 1, CreatedAt: now, UpdatedAt: now}
	if in.Binding != nil {
		binding := *in.Binding
		c.Binding = &binding
	} else {
		bindingHash = c.ID
	}
	q, args, err := setConversationInsertProjection(query.NewInsertBuilder(s.store.Renderer(), "_agent_conversations"), conversationOwner(a), in.ClientID, hash, bindingHash, c).Build()
	if err = conversationExec(ctx, s.store.Database(), q, args, err); err != nil {
		if old, replayErr := lookup(); replayErr == nil {
			return old, nil
		} else {
			var conflict *agentsdk.Error
			if errors.As(replayErr, &conflict) && conflict.Class == "conflict" {
				return c, replayErr
			}
		}
		if in.Binding != nil {
			if old, bindingErr := lookupBinding(); bindingErr == nil {
				if old.Archived || old.AgentID != in.AgentID || old.MemoryEnabled != in.MemoryEnabled || old.MemoryPreference != in.MemoryPreference {
					return c, conversationError("conflict", "binding_conflict")
				}
				return old, nil
			}
		}
		return c, err
	}
	return c, nil
}
func (s *ConversationStore) Get(ctx context.Context, id string, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	return s.get(ctx, s.store.Database(), id, a)
}
func (s *ConversationStore) List(ctx context.Context, in agentsdk.ConversationQuery, a agentsdk.ConversationAuthority) (agentsdk.ConversationPage, error) {
	out := agentsdk.ConversationPage{Items: []agentsdk.Conversation{}}
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	p := []query.Predicate{query.Equal("owner_key", conversationOwner(a))}
	if !in.IncludeArchived {
		p = append(p, query.Equal("archived", 0))
	}
	if in.BeforeID != "" {
		raw, e := base64.RawURLEncoding.DecodeString(in.BeforeID)
		stamp, physicalIDText, ok := strings.Cut(string(raw), ":")
		n, parseErr := strconv.ParseInt(stamp, 10, 64)
		physicalID, physicalIDErr := strconv.ParseInt(physicalIDText, 10, 64)
		if e != nil || !ok || parseErr != nil || physicalIDErr != nil || physicalID < 1 {
			return out, conversationError("bad_request", "cursor_invalid")
		}
		p = append(p, query.Or(query.LessThan("updated_at", n), query.And(query.Equal("updated_at", n), query.LessThan("id", physicalID))))
	}
	if in.Search != "" {
		normalized := strings.ToLower(strings.Join(strings.Fields(in.Search), " "))
		term := strings.NewReplacer("~", "~~", "%", "~%", "_", "~_").Replace(normalized)
		messages := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
			Columns("conversation_id").
			Where(query.And(
				query.Equal("owner_key", conversationOwner(a)),
				query.Equal("item_kind", conversationItemMessage),
				query.LikeEscaped("search_text", "%"+term+"%"),
			))
		p = append(p, query.Or(
			query.LikeEscaped("search_title", "%"+term+"%"),
			query.InSubquery("conversation_id", messages),
		))
	}
	if in.BindingKind != "" || in.BindingKey != "" {
		if !personalMemoryKey(in.BindingKind) || !personalMemoryKey(in.BindingKey) {
			return out, conversationError("bad_request", "binding_invalid")
		}
		p = append(p, query.Equal("binding_kind", in.BindingKind), query.Equal("binding_key", in.BindingKey))
	}
	limit := conversationLimit(in.Limit)
	columns := append([]string{"id"}, conversationProjectionColumns...)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_conversations").Columns(columns...).Where(query.And(p...)).OrderBy(query.Descending("updated_at"), query.Descending("id")).Limit(limit + 1).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return out, err
	}
	n := 0
	last := ""
	for rows.Next() {
		var physicalID int64
		c, _, scanErr := scanConversationProjection(rows, &physicalID)
		if scanErr != nil {
			return out, errorsJoinClose(scanErr, rows)
		}
		n++
		if n > limit {
			out.NextCursor = last
			break
		}
		last = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.UpdatedAt.UnixMilli(), 10) + ":" + strconv.FormatInt(physicalID, 10)))
		out.Items = append(out.Items, c)
	}
	return out, errorsJoinClose(rows.Err(), rows)
}
func (s *ConversationStore) Update(ctx context.Context, id string, in agentsdk.ConversationUpdate, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	var out agentsdk.Conversation
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		c, err := s.get(ctx, tx, id, a)
		if err != nil {
			return err
		}
		if c.Revision != in.ExpectedRevision {
			return conversationError("conflict", "revision_conflict")
		}
		if c.ActiveRunID != "" {
			return conversationError("conflict", "busy")
		}
		if in.Title != nil {
			c.Title = *in.Title
			c.TitleOrigin = agentsdk.ConversationTitleOriginUser
			c.TitleStatus = agentsdk.ConversationTitleStatusReady
		}
		if in.Archived != nil {
			c.Archived = *in.Archived
		}
		if in.MemoryEnabled != nil {
			c.MemoryEnabled = *in.MemoryEnabled
		}
		if in.MemoryPreference != nil {
			c.MemoryPreference = *in.MemoryPreference
		}
		err = s.save(ctx, tx, c, c.Revision, a)
		if err == nil {
			out, err = s.get(ctx, tx, id, a)
		}
		return err
	})
	return out, err
}
func (s *ConversationStore) Delete(ctx context.Context, id string, revision int64, a agentsdk.ConversationAuthority) error {
	requestID := "conversation-delete:" + conversationStringsHash(conversationOwner(a), id, strconv.FormatInt(revision, 10))
	_, err := s.DeleteForRequest(ctx, requestID, id, revision, a)
	return err
}

func (s *ConversationStore) DeleteForRequest(ctx context.Context, requestID, id string, revision int64, a agentsdk.ConversationAuthority) (json.RawMessage, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" || len(requestID) > 96 {
		return nil, conversationError("bad_request", "deletion_request_invalid")
	}
	owner := conversationOwner(a)
	command, err := agentOperationCommand("agent.conversation_delete", "conversation.delete", requestID, []any{id, revision}, a)
	if err != nil {
		return nil, err
	}
	var receipt json.RawMessage
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		claimedReceipt, claimed, claimErr := s.store.operations.Claim(sharedoperation.WithExecutor(ctx, tx), command)
		if claimErr = agentOperationError(claimErr); claimErr != nil {
			return claimErr
		}
		if !claimed {
			if claimedReceipt.Status != sharedoperation.StatusSucceeded {
				return conversationError("conflict", "mutation_in_progress")
			}
			receipt = append(json.RawMessage(nil), claimedReceipt.Result...)
			return nil
		}
		c, err := s.get(ctx, tx, id, a)
		if err != nil {
			return err
		}
		if c.Revision != revision {
			return conversationError("conflict", "revision_conflict")
		}
		q, args, e := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Projections(query.Project(query.CountAll())).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindDelegation), query.Equal("owner_key", owner), query.Or(query.Equal("conversation_id", id), query.Equal("source_conversation_id", id)))).Build()
		if e != nil {
			return e
		}
		var linked int
		if e = tx.QueryRowContext(ctx, q, args...).Scan(&linked); e != nil {
			return e
		}
		if linked > 0 {
			return conversationError("conflict", "conversation_has_delegations")
		}
		if _, err = s.deleteConversationAttachments(ctx, tx, id, a); err != nil {
			return err
		}
		q, args, e = query.NewDeleteBuilder(s.store.Renderer(), "_agent_conversations").Where(query.And(conversationScope(a, id), query.Equal("revision", revision))).Build()
		if err = conversationCAS(ctx, tx, q, args, e); err != nil {
			return err
		}
		for _, table := range []string{conversationItemTable, conversationRunStepTable, conversationStepInputTable, conversationContextParentTable, conversationContextFragmentTable, conversationToolCallTable, conversationStepSourceTable, conversationToolCatalogTable, conversationForkTable, interactionTable} {
			q, args, e := query.NewDeleteBuilder(s.store.Renderer(), table).Where(conversationScope(a, id)).Build()
			if err = conversationExec(ctx, tx, q, args, e); err != nil {
				return err
			}
		}
		q, args, e = query.NewDeleteBuilder(s.store.Renderer(), agentRunTable).Where(conversationRunScope(a, id)).Build()
		if err = conversationExec(ctx, tx, q, args, e); err != nil {
			return err
		}
		if err = s.deleteConversationTaskPlansForSource(ctx, tx, owner, id); err != nil {
			return err
		}
		q, args, e = query.NewDeleteBuilder(s.store.Renderer(), conversationTaskTable).Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("owner_key", owner), query.Equal("source_conversation_id", id))).Build()
		if err = conversationExec(ctx, tx, q, args, e); err != nil {
			return err
		}
		if _, err = s.deleteConversationWorkRows(ctx, tx, workLedgerScope(a, id)); err != nil {
			return err
		}
		receipt, err = marshalDurableJSON(map[string]any{"request_id": requestID, "conversation_id": id, "revision": revision, "completed_at": time.Now().UTC()})
		if err != nil {
			return fmt.Errorf("encode Conversation deletion receipt: %w", err)
		}
		return s.store.operations.Complete(sharedoperation.WithExecutor(ctx, tx), sharedoperation.Completion{OperationID: command.OperationID, Scope: command.Scope, Owner: command.Owner, Kind: command.Kind, IdempotencyKey: command.IdempotencyKey, RequestFingerprint: command.RequestFingerprint, Result: receipt, CompletedAt: time.Now().UTC()})
	})
	return receipt, err
}
func (s *ConversationStore) Messages(ctx context.Context, id string, in agentsdk.ConversationMessageQuery, a agentsdk.ConversationAuthority) (agentsdk.ConversationMessagePage, error) {
	out := agentsdk.ConversationMessagePage{Items: []agentsdk.ConversationMessage{}}
	if _, err := s.Get(ctx, id, a); err != nil {
		return out, err
	}
	p := []query.Predicate{conversationItemScope(a, id, conversationItemMessage)}
	if in.BeforeSeq > 0 {
		p = append(p, query.LessThan("seq", in.BeforeSeq))
	}
	if in.AfterSeq > 0 {
		p = append(p, query.GreaterThan("seq", in.AfterSeq))
	}
	limit := conversationLimit(in.Limit)
	order := query.Descending("seq")
	if in.AfterSeq > 0 {
		order = query.Ascending("seq")
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(query.And(p...)).OrderBy(order).Limit(limit + 1).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		record, scanErr := scanConversationMessageRecord(rows)
		if scanErr != nil {
			return out, errorsJoinClose(scanErr, rows)
		}
		m := record.message
		if len(out.Items) == limit {
			if in.AfterSeq > 0 {
				out.NextAfterSeq = out.Items[len(out.Items)-1].Seq
			} else {
				out.NextBeforeSeq = out.Items[len(out.Items)-1].Seq
			}
			break
		}
		out.Items = append(out.Items, m)
	}
	for i, j := 0, len(out.Items)-1; in.AfterSeq == 0 && i < j; i, j = i+1, j-1 {
		out.Items[i], out.Items[j] = out.Items[j], out.Items[i]
	}
	return out, errorsJoinClose(rows.Err(), rows)
}
func (s *ConversationStore) History(ctx context.Context, id string, after, through int64, limit int, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationMessage, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(query.And(conversationItemScope(a, id, conversationItemMessage), query.GreaterThan("seq", after), query.LessThanOrEqual("seq", through))).OrderBy(query.Ascending("seq")).Limit(limit).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := []agentsdk.ConversationMessage{}
	for rows.Next() {
		record, scanErr := scanConversationMessageRecord(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		out = append(out, record.message)
	}
	return out, errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) insertMessage(ctx context.Context, tx *sql.Tx, m agentsdk.ConversationMessage, a agentsdk.ConversationAuthority) error {
	q, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationItemTable).
		Columns("owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "message_role", "message_has_content", "created_at", "search_text", "payload_json").
		Values(conversationOwner(a), m.ConversationID, conversationItemMessage, strconv.FormatInt(m.Seq, 10), m.ID, m.RunID, m.Seq, m.Role, strings.TrimSpace(m.Content) != "", timeMillisValue(m.CreatedAt), conversationMessageSearchText(m), conversationMessagePayloadParam(m)).Build()
	return conversationExec(ctx, tx, q, args, err)
}

func conversationMessageSearchText(m agentsdk.ConversationMessage) string {
	// Assistant output may contain protected source material whose visibility is
	// reauthorized when history is read. Index only user-authored text so list
	// search cannot become a side channel after source access is revoked.
	if m.Role != "user" {
		return ""
	}
	parts := make([]string, 0, 1+len(m.ContentBlocks))
	if value := strings.TrimSpace(m.Content); value != "" {
		parts = append(parts, value)
	}
	for _, block := range m.ContentBlocks {
		if value := strings.TrimSpace(block.Text); value != "" {
			parts = append(parts, value)
		}
		if block.Image != nil && strings.TrimSpace(block.Image.Filename) != "" {
			parts = append(parts, block.Image.Filename)
		}
		if block.File != nil && strings.TrimSpace(block.File.Filename) != "" {
			parts = append(parts, block.File.Filename)
		}
	}
	return strings.ToLower(strings.Join(strings.Fields(strings.Join(parts, "\n")), " "))
}

func automaticConversationTitle(m agentsdk.ConversationMessage) string {
	candidates := []string{m.Content}
	for _, block := range m.ContentBlocks {
		candidates = append(candidates, block.Text)
		if block.Image != nil {
			candidates = append(candidates, block.Image.Filename)
		}
		if block.File != nil {
			candidates = append(candidates, block.File.Filename)
		}
	}
	for _, candidate := range candidates {
		value := strings.Join(strings.Fields(candidate), " ")
		if value == "" {
			continue
		}
		runes := []rune(value)
		if len(runes) > 48 {
			return string(runes[:48]) + "…"
		}
		return value
	}
	return ""
}
