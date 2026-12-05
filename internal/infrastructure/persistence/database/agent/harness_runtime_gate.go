package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	"github.com/domainry/domainry-orm/query"
)

// ValidateActiveHarnessRuntime is the destructive-upgrade gate. It reads
// physical version columns in one aggregate query; it never decodes the Run
// envelope JSON. Any active row from another Kernel/Handler capability set
// rejects startup until the old deployment has drained it.
func (s *Store) ValidateActiveHarnessRuntime(ctx context.Context, runKind string, kernelDigest, handlerDigest harness.Digest) error {
	if s == nil || s.Database() == nil || ctx == nil || runKind == "" || !kernelDigest.Valid() {
		return fmt.Errorf("Harness Runtime validation input is invalid")
	}
	active := query.And(
		query.Equal("run_kind", runKind),
		query.NotEqual("harness_mode", ""),
		query.In("kernel_status", string(harness.RunStateQueued), string(harness.RunStateRunning), string(harness.RunStateWaiting), string(harness.RunStateRetryScheduled)),
	)
	mismatch := query.Or(
		query.IsNull("harness_spec_digest"), query.Equal("harness_spec_digest", ""),
		query.IsNull("harness_kernel_digest"), query.NotEqual("harness_kernel_digest", string(kernelDigest)),
		query.IsNull("harness_handler_digest"), query.NotEqual("harness_handler_digest", string(handlerDigest)),
		query.IsNull("harness_release_digest"), query.Equal("harness_release_digest", ""),
	)
	statement, args, err := query.NewSelectBuilder(s.Renderer(), agentRunTable).
		Projections(
			query.Project(query.CountAll()),
			query.Project(query.Count(query.CaseWhen(mismatch, query.Column("run_id")))),
		).
		Where(active).Build()
	if err != nil {
		return fmt.Errorf("build active %s Harness Runtime validation: %w", runKind, err)
	}
	var activeCount, mismatchCount int
	if err = s.Database().QueryRowContext(ctx, statement, args...).Scan(&activeCount, &mismatchCount); err != nil {
		return fmt.Errorf("validate active %s Harness Runtime snapshots: %w", runKind, err)
	}
	if mismatchCount != 0 {
		return fmt.Errorf("%s Harness Runtime cannot start: %d of %d active Run snapshot(s) require another Kernel/Handler capability; drain the old deployment first", runKind, mismatchCount, activeCount)
	}
	return nil
}

// ValidateTargetRelease proves that every active Run snapshot is declared by
// the rollback target. A different Release digest alone is allowed when the
// immutable HarnessSpec digest is identical; a different spec requires the
// caller to Deploy Drain to zero active Runs and validate again.
func (s *Store) ValidateTargetRelease(ctx context.Context, target releasegovernance.Manifest) error {
	if s == nil || s.Database() == nil || ctx == nil || !target.Valid() {
		return fmt.Errorf("rollback target validation input is invalid")
	}
	active := query.And(
		query.NotEqual("harness_mode", ""),
		query.In("kernel_status", string(harness.RunStateQueued), string(harness.RunStateRunning), string(harness.RunStateWaiting), string(harness.RunStateRetryScheduled)),
	)
	mismatch := query.Or(
		query.IsNull("harness_spec_digest"), query.NotEqual("harness_spec_digest", target.Spec().HarnessSpecDigest),
		query.IsNull("harness_release_digest"), query.Equal("harness_release_digest", ""),
	)
	statement, args, err := query.NewSelectBuilder(s.Renderer(), agentRunTable).
		Projections(
			query.Project(query.CountAll()),
			query.Project(query.Count(query.CaseWhen(mismatch, query.Column("run_id")))),
		).Where(active).Build()
	if err != nil {
		return fmt.Errorf("build rollback target snapshot validation: %w", err)
	}
	var activeCount, mismatchCount int
	if err = s.Database().QueryRowContext(ctx, statement, args...).Scan(&activeCount, &mismatchCount); err != nil {
		return fmt.Errorf("validate rollback target active snapshots: %w", err)
	}
	if mismatchCount != 0 {
		return errors.Join(releasegovernance.ErrActiveSnapshotIncompatible, fmt.Errorf("target release cannot take over %d of %d active Run snapshot(s)", mismatchCount, activeCount))
	}
	return nil
}

func (s *ConversationStore) ValidateActiveHarnessRuntime(ctx context.Context, runKind string, kernelDigest, handlerDigest harness.Digest) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("Conversation Harness Runtime validation store is unavailable")
	}
	return s.store.ValidateActiveHarnessRuntime(ctx, runKind, kernelDigest, handlerDigest)
}

func (s *AgentTaskRunStore) ValidateActiveHarnessRuntime(ctx context.Context, runKind string, kernelDigest, handlerDigest harness.Digest) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("Agent Run Harness Runtime validation store is unavailable")
	}
	return s.store.ValidateActiveHarnessRuntime(ctx, runKind, kernelDigest, handlerDigest)
}
