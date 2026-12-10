package driver

import (
	"context"
	"database/sql"
	"fmt"

	ormdriver "github.com/domainry/domainry-orm/driver"
	"github.com/domainry/domainry-orm/query"
	ormschema "github.com/domainry/domainry-orm/schema"
	"github.com/domainry/domainry-orm/sqlhost"
)

type AgentSchemaPlan struct {
	RunTable          string
	SchedulerSequence string
}

func (plan AgentSchemaPlan) Validate() error {
	if plan.RunTable == "" || plan.SchedulerSequence == "" {
		return fmt.Errorf("Agent schema dialect plan is invalid")
	}
	return nil
}

// HarnessAtomicAssignment is one literal column assignment in a dialect-owned
// atomic Harness commit. Business repositories describe the desired physical
// mutation; the selected database Engine owns how it becomes one statement.
type HarnessAtomicAssignment struct {
	Column string
	Value  any
}

type HarnessAtomicInsert struct {
	Table   string
	Columns []string
	Values  []any
}

type HarnessAtomicUpdate struct {
	Table       string
	Assignments []HarnessAtomicAssignment
	Predicate   query.Predicate
}

type HarnessAtomicCommitPlan struct {
	RunTable          string
	RunAssignments    []HarnessAtomicAssignment
	RunPredicate      query.Predicate
	Journal           HarnessAtomicInsert
	EffectInsert      *HarnessAtomicInsert
	EffectUpdate      *HarnessAtomicUpdate
	ProjectionUpdates []HarnessAtomicUpdate
	ProjectionInserts []HarnessAtomicInsert
}

func (plan HarnessAtomicCommitPlan) Validate() error {
	if plan.RunTable == "" || len(plan.RunAssignments) == 0 || plan.RunPredicate == nil ||
		plan.Journal.Table == "" || len(plan.Journal.Columns) == 0 || len(plan.Journal.Columns) != len(plan.Journal.Values) ||
		plan.EffectInsert != nil && plan.EffectUpdate != nil {
		return fmt.Errorf("Harness atomic commit plan is invalid")
	}
	for _, assignment := range plan.RunAssignments {
		if assignment.Column == "" {
			return fmt.Errorf("Harness atomic Run assignment is invalid")
		}
	}
	if plan.EffectInsert != nil && (plan.EffectInsert.Table == "" || len(plan.EffectInsert.Columns) == 0 || len(plan.EffectInsert.Columns) != len(plan.EffectInsert.Values)) {
		return fmt.Errorf("Harness atomic Effect insert is invalid")
	}
	if plan.EffectUpdate != nil && (plan.EffectUpdate.Table == "" || len(plan.EffectUpdate.Assignments) == 0 || plan.EffectUpdate.Predicate == nil) {
		return fmt.Errorf("Harness atomic Effect update is invalid")
	}
	for _, update := range plan.ProjectionUpdates {
		if update.Table == "" || len(update.Assignments) == 0 || update.Predicate == nil {
			return fmt.Errorf("Harness atomic projection update is invalid")
		}
	}
	for _, insert := range plan.ProjectionInserts {
		if insert.Table == "" || len(insert.Columns) == 0 || len(insert.Columns) != len(insert.Values) {
			return fmt.Errorf("Harness atomic projection insert is invalid")
		}
	}
	return nil
}

type HarnessAtomicCommitResult struct {
	Supported bool
	Applied   bool
}

type AtomicUpsert struct {
	HarnessAtomicInsert
	ConflictColumns []string
	UpdateColumns   []string
}

type AgentTaskAtomicAdmissionPlan struct {
	Run         HarnessAtomicInsert
	ReadyQueue  AtomicUpsert
	Clock       AtomicUpsert
	WorkerScope AtomicUpsert
}

func (plan AgentTaskAtomicAdmissionPlan) Validate() error {
	values := []AtomicUpsert{{HarnessAtomicInsert: plan.Run}, plan.ReadyQueue, plan.Clock, plan.WorkerScope}
	for index, value := range values {
		if value.Table == "" || len(value.Columns) == 0 || len(value.Columns) != len(value.Values) {
			return fmt.Errorf("Agent Task atomic admission mutation %d is invalid", index)
		}
		if index > 0 && len(value.ConflictColumns) == 0 {
			return fmt.Errorf("Agent Task atomic admission conflict target %d is invalid", index)
		}
	}
	return nil
}

type AgentTaskAtomicAdmissionResult struct {
	Supported bool
	Applied   bool
}

const (
	ConversationInputAdmissionApplied     = "applied"
	ConversationInputAdmissionReplayed    = "replayed"
	ConversationInputAdmissionLeaseLost   = "lease_lost"
	ConversationInputAdmissionMissing     = "input_missing"
	ConversationInputAdmissionInvalidated = "input_invalidated"
	ConversationInputAdmissionDrift       = "input_projection_drift"
	ConversationInputAdmissionConflict    = "input_admission_conflict"
)

// ConversationInputAdmissionPlan describes one authorization fact that must
// advance the frozen input, Run event sequence, and immutable event journal as
// one database statement. Concrete Engines own the SQL; repositories never
// branch on a database name.
type ConversationInputAdmissionPlan struct {
	RunTable, InputTable, ItemTable       string
	RunKind, ScopeKey, OwnerKey           string
	ConversationID, RunID                 string
	RunStatus, LeaseOwner                 string
	Fence, LeaseValidAfter                int64
	ExpectedAttempt, Step                 int
	InputRevision                         int64
	InputFrozenStatus, AuthorizationEpoch string
	EventItemKind, EventPayloadJSON       string
	OccurredAt                            int64
}

func (plan ConversationInputAdmissionPlan) Validate() error {
	if plan.RunTable == "" || plan.InputTable == "" || plan.ItemTable == "" ||
		plan.RunKind == "" || plan.ScopeKey == "" || plan.OwnerKey == "" ||
		plan.ConversationID == "" || plan.RunID == "" || plan.RunStatus == "" || plan.LeaseOwner == "" ||
		plan.Fence <= 0 || plan.LeaseValidAfter <= 0 || plan.ExpectedAttempt <= 0 || plan.Step < -1 ||
		plan.InputRevision <= 0 || plan.InputFrozenStatus == "" || plan.AuthorizationEpoch == "" ||
		plan.EventItemKind == "" || plan.EventPayloadJSON == "" || plan.OccurredAt <= 0 {
		return fmt.Errorf("Conversation input admission plan is invalid")
	}
	return nil
}

type ConversationInputAdmissionResult struct {
	Supported bool
	Outcome   string
}

const (
	ConversationModelInputFreezeApplied   = "applied"
	ConversationModelInputFreezeReplayed  = "replayed"
	ConversationModelInputFreezeLeaseLost = "lease_lost"
	ConversationModelInputFreezeConflict  = "freeze_conflict"
)

// AtomicRowsInsert is a bounded multi-row mutation owned by a database Engine.
// The repository supplies typed physical values; the selected Engine decides
// how the rows participate in one dialect-native atomic statement.
type AtomicRowsInsert struct {
	Table   string
	Columns []string
	Rows    [][]any
}

func (insert AtomicRowsInsert) Validate() error {
	if len(insert.Rows) == 0 {
		return nil
	}
	if insert.Table == "" || len(insert.Columns) == 0 {
		return fmt.Errorf("atomic row insert is invalid")
	}
	for index, row := range insert.Rows {
		if len(row) != len(insert.Columns) {
			return fmt.Errorf("atomic row insert row %d is invalid", index)
		}
	}
	return nil
}

// ConversationModelInputFreezePlan persists one immutable model input and all
// of its lineage/audit projections under the claimed Run fence.
type ConversationModelInputFreezePlan struct {
	RunTable, ItemTable             string
	RunKind, ScopeKey, OwnerKey     string
	ConversationID, RunID           string
	RunStatus, LeaseOwner           string
	Fence, LeaseValidAfter          int64
	ExpectedAttempt, Step           int
	InputRevision                   int64
	Input, Sources, Fragments       AtomicRowsInsert
	Parents                         []AtomicRowsInsert
	EventItemKind, EventPayloadJSON string
	ContextJSON                     string
	OccurredAt                      int64
}

func (plan ConversationModelInputFreezePlan) Validate() error {
	if plan.RunTable == "" || plan.ItemTable == "" || plan.RunKind == "" || plan.ScopeKey == "" || plan.OwnerKey == "" ||
		plan.ConversationID == "" || plan.RunID == "" || plan.RunStatus == "" || plan.LeaseOwner == "" ||
		plan.Fence <= 0 || plan.LeaseValidAfter <= 0 || plan.ExpectedAttempt <= 0 || plan.Step < -1 || plan.InputRevision <= 0 ||
		len(plan.Input.Rows) != 1 || plan.OccurredAt <= 0 || (plan.ContextJSON == "") != (plan.EventPayloadJSON == "" || plan.EventItemKind == "") {
		return fmt.Errorf("Conversation model input freeze plan is invalid")
	}
	for _, insert := range append([]AtomicRowsInsert{plan.Input, plan.Sources, plan.Fragments}, plan.Parents...) {
		if err := insert.Validate(); err != nil {
			return err
		}
	}
	return nil
}

type ConversationModelInputFreezeResult struct {
	Supported bool
	Outcome   string
}

type AgentTaskAtomicClaimPlan struct {
	RunUpdate           *query.UpdateBuilder
	ReturningColumns    []string
	Journal             *HarnessAtomicInsert
	DeleteReadyQueue    bool
	ReadyQueueTable     string
	ReadyQueueTenantID  string
	ReadyQueueRunID     string
	SchedulerSequence   string
	SchedulerScopeTable string
	SchedulerQueueKey   string
	SchedulerTenantID   string
	SchedulerUpdatedAt  int64
}

// ConversationAtomicClaimPlan describes the post-candidate mutation for a
// brand-new queued Conversation Run. Candidate, Conversation and capacity
// validation have already completed inside the caller transaction. A concrete
// Engine may combine the Run CAS, immutable start event, Ready Queue removal
// and fairness advancement into one dialect-native statement.
type ConversationAtomicClaimPlan struct {
	RunUpdate           *query.UpdateBuilder
	Event               HarnessAtomicInsert
	ReadyQueueTable     string
	ReadyQueueScopeKey  string
	ReadyQueueRunID     string
	SchedulerScopeTable string
	SchedulerQueueKey   string
	SchedulerTenantID   string
	SchedulerSubjectID  string
	SchedulerSequence   int64
	SchedulerUpdatedAt  int64
}

func (plan ConversationAtomicClaimPlan) Validate() error {
	if plan.RunUpdate == nil || plan.Event.Table == "" || len(plan.Event.Columns) == 0 || len(plan.Event.Columns) != len(plan.Event.Values) ||
		plan.ReadyQueueTable == "" || plan.ReadyQueueScopeKey == "" || plan.ReadyQueueRunID == "" ||
		plan.SchedulerScopeTable == "" || plan.SchedulerQueueKey == "" || plan.SchedulerTenantID == "" || plan.SchedulerSubjectID == "" ||
		plan.SchedulerSequence <= 0 || plan.SchedulerUpdatedAt <= 0 {
		return fmt.Errorf("Conversation atomic claim plan is invalid")
	}
	return nil
}

type AgentTaskSystemCandidatePlan struct {
	RunTable            string
	WorkerScopeTable    string
	SchedulerClockTable string
	SchedulerScopeTable string
	ReturningColumns    []string
	QueueKey            string
	WorkerOwner         string
	ReadyAt             int64
	RecoveryStaleBefore int64
	// LockCandidate is used only inside a caller-owned transaction. Each
	// database Engine maps it to its own non-blocking row-claim primitive.
	LockCandidate bool
}

func (plan AgentTaskSystemCandidatePlan) Validate() error {
	if plan.RunTable == "" || plan.WorkerScopeTable == "" || plan.SchedulerClockTable == "" || plan.SchedulerScopeTable == "" || len(plan.ReturningColumns) == 0 || plan.QueueKey == "" || plan.WorkerOwner == "" || plan.ReadyAt <= 0 || plan.RecoveryStaleBefore <= 0 {
		return fmt.Errorf("Agent Task system candidate plan is invalid")
	}
	return nil
}

func (plan AgentTaskAtomicClaimPlan) Validate() error {
	if plan.RunUpdate == nil || len(plan.ReturningColumns) == 0 ||
		plan.ReadyQueueTable == "" || plan.ReadyQueueTenantID == "" || plan.ReadyQueueRunID == "" || plan.SchedulerSequence == "" || plan.SchedulerScopeTable == "" || plan.SchedulerQueueKey == "" || plan.SchedulerTenantID == "" || plan.SchedulerUpdatedAt <= 0 {
		return fmt.Errorf("Agent Task atomic claim plan is invalid")
	}
	if plan.Journal != nil && (plan.Journal.Table == "" || len(plan.Journal.Columns) == 0 || len(plan.Journal.Columns) != len(plan.Journal.Values)) {
		return fmt.Errorf("Agent Task atomic claim Journal is invalid")
	}
	return nil
}

// Engine is the complete database behavior selected at composition time.
// Database-specific SQL never branches inside repositories: each concrete
// PostgreSQL, MySQL or SQLite engine owns its locking semantics here.
type Engine interface {
	ormdriver.Profile
	BuildAgentSchemaDialectStatements(ormschema.Renderer, AgentSchemaPlan) ([]string, error)
	SupportsHarnessAtomicCommit() bool
	CommitHarnessAtomically(context.Context, sqlhost.Database, query.Renderer, HarnessAtomicCommitPlan) (HarnessAtomicCommitResult, error)
	CommitAgentTaskAdmission(context.Context, sqlhost.Database, query.Renderer, AgentTaskAtomicAdmissionPlan) (AgentTaskAtomicAdmissionResult, error)
	CommitConversationInputAdmission(context.Context, sqlhost.Database, query.Renderer, ConversationInputAdmissionPlan) (ConversationInputAdmissionResult, error)
	CommitConversationModelInputFreeze(context.Context, sqlhost.Database, query.Renderer, ConversationModelInputFreezePlan) (ConversationModelInputFreezeResult, error)
	SupportsAgentTaskAtomicClaim() bool
	BuildAgentTaskSystemCandidate(query.Renderer, AgentTaskSystemCandidatePlan) (string, []any, bool, error)
	BuildAgentTaskAtomicClaim(query.Renderer, AgentTaskAtomicClaimPlan) (string, []any, bool, error)
	BuildConversationAtomicClaim(query.Renderer, ConversationAtomicClaimPlan) (string, []any, bool, error)
	BuildAgentTaskClaimUpdate(*query.UpdateBuilder, []string) (string, []any, bool, error)
	ApplyReadyQueueClaimLock(*query.SelectBuilder, string, bool) (*query.SelectBuilder, error)
	ReserveReadyQueueTurn(context.Context, *sql.Tx, query.Renderer, string, string, int64) (int64, int64, error)
	TryLockReadyQueueRecovery(context.Context, *sql.Tx, query.Renderer, string, string, int64) (bool, error)
	TryLockWorkerScope(context.Context, *sql.Tx, query.Renderer, string, string, string, int64) (bool, error)
	BuildAgentTaskToolLedgerLock(query.Renderer, string, string, query.Predicate, []string) (string, []any, error)
	SupportsHarnessSetBasedMaintenance() bool
}
