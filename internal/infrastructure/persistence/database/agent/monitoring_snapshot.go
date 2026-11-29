package agent

import (
	"context"
	"fmt"
	"math"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-orm/query"
)

const monitoringWorkspaceGroupLimit = 10000
const monitoringWorkLedgerLimit = 1000

// AgentMonitoringSnapshot projects only aggregate operational facts from the
// same tables and configured limits used by Agent admission and workers. It
// never returns a workspace, user, run, model, tool or payload identity.
func (s *ConversationStore) AgentMonitoringSnapshot(ctx context.Context, observedAt time.Time) (monitoringmodel.PersistenceSnapshot, error) {
	if s == nil || s.store == nil || s.store.Database() == nil {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("Agent monitoring persistence is unavailable")
	}
	if observedAt.IsZero() {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("Agent monitoring observation time is required")
	}
	observedAt = observedAt.UTC()
	snapshot := monitoringmodel.PersistenceSnapshot{
		ObservedAt: observedAt,
		Window:     monitoringmodel.CompletionWindow,
		WaitingByReason: map[string]int{
			"needs_reconciliation": 0,
			"queued":               0,
			"retry_scheduled":      0,
			"waiting_approval":     0,
			"waiting_confirmation": 0,
			"waiting_user":         0,
		},
		ModelBudgetKnown: true,
		ModelBudgetLimit: 1,
	}
	if limits, configured := s.conversationExecutionLimits(); configured {
		snapshot.CapacityConfigured = true
		snapshot.WorkspaceQueueLimit = limits.MaxQueuedPerWorkspace
		snapshot.WorkspaceRunningLimit = limits.MaxRunningPerWorkspace
	}

	runStatuses, runOldest, err := s.monitoringRunStatuses(ctx)
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	for key, count := range runStatuses {
		switch key {
		case agentRunKindConversation + ":queued", agentRunKindTask + ":" + string(agentmodel.AgentTaskRunPending):
			snapshot.WaitingByReason["queued"] += count
		case agentRunKindTask + ":" + string(agentmodel.AgentTaskRunRetryScheduled):
			snapshot.WaitingByReason["retry_scheduled"] += count
		case agentRunKindTask + ":" + string(agentmodel.AgentTaskRunWaitingApproval):
			snapshot.WaitingByReason["waiting_approval"] += count
		case agentRunKindConversation + ":waiting_confirmation":
			snapshot.WaitingByReason["waiting_confirmation"] += count
		case agentRunKindConversation + ":waiting_user":
			snapshot.WaitingByReason["waiting_user"] += count
		case agentRunKindConversation + ":needs_reconciliation":
			snapshot.WaitingByReason["needs_reconciliation"] += count
		}
	}

	taskQueued, taskOldest, err := s.monitoringConversationTaskQueue(ctx)
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.WaitingByReason["queued"] += taskQueued
	oldestMillis := oldestPositive(runOldest, taskOldest)
	for _, count := range snapshot.WaitingByReason {
		snapshot.QueueDepth += count
	}
	if snapshot.QueueDepth > 0 && oldestMillis > 0 && oldestMillis <= observedAt.UnixMilli() {
		snapshot.OldestQueuedAge = observedAt.Sub(time.UnixMilli(oldestMillis).UTC())
	}

	snapshot.LiveRunning, err = s.monitoringLiveRunning(ctx, observedAt)
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	queuedByWorkspace, err := s.monitoringWorkspaceCounts(ctx, agentRunTable,
		query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("status", "queued")), "workspace_id")
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	queuedTasksByWorkspace, err := s.monitoringWorkspaceCounts(ctx, conversationTaskTable,
		query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("status", agentsdk.ConversationTaskStatusQueued)), "workspace_key")
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	for workspace, count := range queuedTasksByWorkspace {
		queuedByWorkspace[workspace] += count
	}
	snapshot.PeakWorkspaceQueue = peakCount(queuedByWorkspace)
	runningByWorkspace, err := s.monitoringWorkspaceCounts(ctx, agentRunTable,
		query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("status", "running")), "workspace_id")
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.PeakWorkspaceRunning = peakCount(runningByWorkspace)

	cutoff := observedAt.Add(-snapshot.Window).UnixMilli()
	arrivals, err := s.monitoringCount(ctx, agentRunTable, query.And(
		query.In("run_kind", agentRunKindTask, agentRunKindConversation),
		query.GreaterThanOrEqual("created_at", cutoff),
	))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	goodPredicate := query.Or(
		query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("status", "completed")),
		query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("status", string(agentmodel.AgentTaskRunSucceeded))),
	)
	badPredicate := query.Or(
		query.And(agentRunKindPredicate(agentRunKindConversation), query.In("status", "failed", "cancelled")),
		query.And(agentRunKindPredicate(agentRunKindTask), query.In("status",
			string(agentmodel.AgentTaskRunManualReview), string(agentmodel.AgentTaskRunRejected), string(agentmodel.AgentTaskRunNoResult),
			string(agentmodel.AgentTaskRunFailed), string(agentmodel.AgentTaskRunCancelled), string(agentmodel.AgentTaskRunDeadLetter))),
	)
	snapshot.CompletionGood, err = s.monitoringCount(ctx, agentRunTable, query.And(goodPredicate, query.GreaterThanOrEqual("updated_at", cutoff)))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.CompletionBad, err = s.monitoringCount(ctx, agentRunTable, query.And(badPredicate, query.GreaterThanOrEqual("updated_at", cutoff)))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.CompletionTotal = snapshot.CompletionGood + snapshot.CompletionBad
	seconds := snapshot.Window.Seconds()
	snapshot.ArrivalRate = float64(arrivals) / seconds
	snapshot.CompletionRate = float64(snapshot.CompletionTotal) / seconds

	if err := s.monitoringModelBudget(ctx, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	return snapshot, nil
}

func (s *ConversationStore) monitoringRunStatuses(ctx context.Context) (map[string]int, int64, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Projections(query.Project(query.Column("run_kind")), query.Project(query.Column("status")), query.Project(query.CountAll()), query.Project(query.Min(query.Column("created_at")))).
		Where(query.In("run_kind", agentRunKindTask, agentRunKindConversation)).
		GroupBy(query.Column("run_kind"), query.Column("status")).Build()
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	counts, oldest := map[string]int{}, int64(0)
	for rows.Next() {
		var kind, status string
		var count int
		var created int64
		if err = rows.Scan(&kind, &status, &count, &created); err != nil {
			return nil, 0, err
		}
		counts[kind+":"+status] = count
		switch kind + ":" + status {
		case agentRunKindConversation + ":queued",
			agentRunKindConversation + ":waiting_confirmation",
			agentRunKindConversation + ":waiting_user",
			agentRunKindConversation + ":needs_reconciliation",
			agentRunKindTask + ":" + string(agentmodel.AgentTaskRunPending),
			agentRunKindTask + ":" + string(agentmodel.AgentTaskRunRetryScheduled),
			agentRunKindTask + ":" + string(agentmodel.AgentTaskRunWaitingApproval):
			oldest = oldestPositive(oldest, created)
		}
	}
	return counts, oldest, rows.Err()
}

func (s *ConversationStore) monitoringConversationTaskQueue(ctx context.Context) (int, int64, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
		Projections(query.Project(query.CountAll()), query.Project(query.Min(query.Column("created_at")))).
		Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("status", agentsdk.ConversationTaskStatusQueued))).Build()
	if err != nil {
		return 0, 0, err
	}
	var count int
	var oldest *int64
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count, &oldest); err != nil {
		return 0, 0, err
	}
	if oldest == nil {
		return count, 0, nil
	}
	return count, *oldest, nil
}

func (s *ConversationStore) monitoringLiveRunning(ctx context.Context, observedAt time.Time) (int, error) {
	return s.monitoringCount(ctx, agentRunTable, query.And(
		query.In("run_kind", agentRunKindTask, agentRunKindConversation),
		query.Equal("status", "running"),
		query.GreaterThan("lease_expires_at", observedAt.UnixMilli()),
	))
}

func (s *ConversationStore) monitoringWorkspaceCounts(ctx context.Context, table string, predicate query.Predicate, column string) (map[string]int, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).
		Projections(query.Project(query.Column(column)), query.Project(query.CountAll())).
		Where(predicate).GroupBy(query.Column(column)).Limit(monitoringWorkspaceGroupLimit + 1).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var workspace *string
		var count int
		if err = rows.Scan(&workspace, &count); err != nil {
			return nil, err
		}
		if workspace != nil && *workspace != "" {
			counts[*workspace] = count
		}
		if len(counts) > monitoringWorkspaceGroupLimit {
			return nil, fmt.Errorf("Agent monitoring workspace cardinality exceeds collection bound")
		}
	}
	return counts, rows.Err()
}

func (s *ConversationStore) monitoringCount(ctx context.Context, table string, predicate query.Predicate) (int, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).
		Projections(query.Project(query.CountAll())).Where(predicate).Build()
	if err != nil {
		return 0, err
	}
	var count int
	err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count)
	return count, err
}

func (s *ConversationStore) monitoringModelBudget(ctx context.Context, snapshot *monitoringmodel.PersistenceSnapshot) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkBudgetTable).
		Columns("payload_json").OrderBy(query.Descending("updated_at")).Limit(monitoringWorkLedgerLimit + 1).Build()
	if err != nil {
		return err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > monitoringWorkLedgerLimit {
			snapshot.ModelBudgetKnown = false
			return nil
		}
		var raw []byte
		var ledger conversationWorkLedger
		if err = rows.Scan(&raw); err != nil {
			return err
		}
		if err = unmarshalDurableJSON(raw, &ledger); err != nil {
			return err
		}
		if len(ledger.Reservations) == 0 {
			continue
		}
		snapshot.ModelBudgetConfigured = true
		reservedInput, reservedOutput, reservedDuration, reservedCost := int64(0), int64(0), int64(0), float64(0)
		costKnown := ledger.Usage.CostKnown
		for _, reservation := range ledger.Reservations {
			reservedInput += reservation.InputTokenUpperBound
			reservedOutput += reservation.MaxOutputTokens
			reservedDuration += reservation.MaxDurationMilliseconds
			if ledger.Budget.MaxModelCost != nil {
				if reservation.Price == nil || reservation.Price.Currency != ledger.Budget.Currency {
					costKnown = false
				} else {
					reservedCost += workReservationCost(reservation.ConversationWorkStepReservation, reservation.InputTokenUpperBound, reservation.MaxOutputTokens)
				}
			}
		}
		ratios := []float64{
			float64(ledger.Usage.InputTokens+reservedInput) / float64(ledger.Budget.MaxInputTokens),
			float64(ledger.Usage.OutputTokens+reservedOutput) / float64(ledger.Budget.MaxOutputTokens),
			float64(ledger.Usage.DurationMilliseconds+reservedDuration) / float64(ledger.Budget.MaxDurationSeconds*1000),
		}
		if ledger.Budget.MaxModelCost != nil {
			if !costKnown || *ledger.Budget.MaxModelCost <= 0 {
				snapshot.ModelBudgetKnown = false
				continue
			}
			ratios = append(ratios, (ledger.Usage.ModelCost+reservedCost)/(*ledger.Budget.MaxModelCost))
		}
		for _, ratio := range ratios {
			if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 {
				snapshot.ModelBudgetKnown = false
				continue
			}
			snapshot.ModelBudgetCurrent = math.Max(snapshot.ModelBudgetCurrent, ratio)
		}
	}
	return rows.Err()
}

func oldestPositive(values ...int64) int64 {
	var oldest int64
	for _, value := range values {
		if value > 0 && (oldest == 0 || value < oldest) {
			oldest = value
		}
	}
	return oldest
}

func peakCount(values map[string]int) int {
	peak := 0
	for _, value := range values {
		peak = max(peak, value)
	}
	return peak
}
