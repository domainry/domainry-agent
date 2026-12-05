package agent

import (
	"context"
	"fmt"
	"time"

	ormdialect "github.com/domainry/domainry-orm/dialect"
)

// HarnessRetentionPolicy deliberately has no independent Journal, Effect or
// Trace TTL. Those records are recovery/audit evidence and remain for the
// complete product retention of their parent Run. Only delivered Outbox rows
// have an independent technical TTL; orphan evidence is safe to remove after
// the parent Run's owner has already completed product retention.
type HarnessRetentionPolicy struct {
	DeliveredOutboxTTL time.Duration
	ChunkSize          int
}

func NewHarnessRetentionPolicy(deliveredOutboxTTL time.Duration, chunkSize int) (HarnessRetentionPolicy, error) {
	policy := HarnessRetentionPolicy{DeliveredOutboxTTL: deliveredOutboxTTL, ChunkSize: chunkSize}
	if deliveredOutboxTTL <= 0 || chunkSize < 1 || chunkSize > 5000 {
		return HarnessRetentionPolicy{}, fmt.Errorf("Harness retention policy is invalid")
	}
	return policy, nil
}

type HarnessRetentionReport struct {
	Outbox             int64
	EffectDependencies int64
	Effects            int64
	Journal            int64
	MayHaveMore        bool
}

func (report HarnessRetentionReport) DeletedRows() int64 {
	return report.Outbox + report.EffectDependencies + report.Effects + report.Journal
}

// HarnessRetentionStore owns one bounded PostgreSQL retention checkpoint. One
// call issues one set-based SQL statement; the operations layer decides when
// to schedule another chunk and owns logging/retry policy.
type HarnessRetentionStore struct {
	store  *Store
	policy HarnessRetentionPolicy
}

func NewHarnessRetentionStore(store *Store, policy HarnessRetentionPolicy) (*HarnessRetentionStore, error) {
	if store == nil || store.Database() == nil || store.Renderer() == nil || store.Profile() == nil {
		return nil, fmt.Errorf("Harness retention store dependencies are incomplete")
	}
	if store.Profile().Name() != ormdialect.Postgres {
		return nil, fmt.Errorf("Harness retention requires PostgreSQL")
	}
	if _, err := NewHarnessRetentionPolicy(policy.DeliveredOutboxTTL, policy.ChunkSize); err != nil {
		return nil, err
	}
	return &HarnessRetentionStore{store: store, policy: policy}, nil
}

func (retention *HarnessRetentionStore) Cleanup(ctx context.Context, now time.Time) (HarnessRetentionReport, error) {
	if retention == nil || retention.store == nil {
		return HarnessRetentionReport{}, fmt.Errorf("Harness retention store is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return HarnessRetentionReport{}, err
	}
	if now.IsZero() {
		return HarnessRetentionReport{}, fmt.Errorf("Harness retention checkpoint time is required")
	}
	renderer := retention.store.Renderer()
	runs := renderer.Table(agentRunTable)
	outbox := renderer.Table(harnessRunOutboxTable)
	dependencies := renderer.Table(harnessRunEffectDependencyTable)
	effects := renderer.Table(harnessRunEffectTable)
	journal := renderer.Table(harnessRunJournalTable)
	statement := `WITH
outbox_candidates AS MATERIALIZED (
    SELECT candidate.id
    FROM ` + outbox + ` AS candidate
    WHERE (candidate.delivered_at IS NOT NULL AND candidate.delivered_at <= $1)
       OR NOT EXISTS (
            SELECT 1 FROM ` + runs + ` AS parent
            WHERE parent.run_kind = candidate.run_namespace
              AND parent.scope_key = candidate.scope_key
              AND parent.run_id = candidate.run_id
       )
    ORDER BY candidate.id
    LIMIT $2
    FOR UPDATE SKIP LOCKED
),
deleted_outbox AS (
    DELETE FROM ` + outbox + ` AS target
    USING outbox_candidates AS candidate
    WHERE target.id = candidate.id
    RETURNING 1
),
dependency_candidates AS MATERIALIZED (
    SELECT candidate.id
    FROM ` + dependencies + ` AS candidate
    WHERE NOT EXISTS (
        SELECT 1 FROM ` + runs + ` AS parent
        WHERE parent.run_kind = candidate.run_namespace
          AND parent.scope_key = candidate.scope_key
          AND parent.run_id = candidate.run_id
    )
    ORDER BY candidate.id
    LIMIT $2
    FOR UPDATE SKIP LOCKED
),
deleted_dependencies AS (
    DELETE FROM ` + dependencies + ` AS target
    USING dependency_candidates AS candidate
    WHERE target.id = candidate.id
    RETURNING 1
),
effect_candidates AS MATERIALIZED (
    SELECT candidate.id
    FROM ` + effects + ` AS candidate
    WHERE NOT EXISTS (
        SELECT 1 FROM ` + runs + ` AS parent
        WHERE parent.run_kind = candidate.run_namespace
          AND parent.scope_key = candidate.scope_key
          AND parent.run_id = candidate.run_id
    )
    ORDER BY candidate.id
    LIMIT $2
    FOR UPDATE SKIP LOCKED
),
deleted_effects AS (
    DELETE FROM ` + effects + ` AS target
    USING effect_candidates AS candidate
    WHERE target.id = candidate.id
    RETURNING 1
),
journal_candidates AS MATERIALIZED (
    SELECT candidate.id
    FROM ` + journal + ` AS candidate
    WHERE NOT EXISTS (
        SELECT 1 FROM ` + runs + ` AS parent
        WHERE parent.run_kind = candidate.run_namespace
          AND parent.scope_key = candidate.scope_key
          AND parent.run_id = candidate.run_id
    )
    ORDER BY candidate.id
    LIMIT $2
    FOR UPDATE SKIP LOCKED
),
deleted_journal AS (
    DELETE FROM ` + journal + ` AS target
    USING journal_candidates AS candidate
    WHERE target.id = candidate.id
    RETURNING 1
)
SELECT
    (SELECT COUNT(*) FROM deleted_outbox),
    (SELECT COUNT(*) FROM deleted_dependencies),
    (SELECT COUNT(*) FROM deleted_effects),
    (SELECT COUNT(*) FROM deleted_journal)`

	cutoff := now.UTC().Add(-retention.policy.DeliveredOutboxTTL).UnixMilli()
	var report HarnessRetentionReport
	if err := retention.store.Database().QueryRowContext(ctx, statement, cutoff, retention.policy.ChunkSize).Scan(
		&report.Outbox, &report.EffectDependencies, &report.Effects, &report.Journal,
	); err != nil {
		return HarnessRetentionReport{}, fmt.Errorf("clean Harness retention checkpoint: %w", err)
	}
	chunk := int64(retention.policy.ChunkSize)
	report.MayHaveMore = report.Outbox == chunk || report.EffectDependencies == chunk || report.Effects == chunk || report.Journal == chunk
	return report, nil
}
