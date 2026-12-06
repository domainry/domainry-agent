package application

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	lifecyclecontract "github.com/domainry/domainry-lifecycle-sdk/contract"
	lifecyclemodel "github.com/domainry/domainry-lifecycle-sdk/model"
)

type LifecycleExecutor struct {
	repository dataaccess.LifecycleBatchRepository
	archives   lifecyclecontract.ArchiveWriter
}

func NewLifecycleExecutor(repository dataaccess.LifecycleBatchRepository, archives lifecyclecontract.ArchiveWriter) lifecyclecontract.OwnerLifecycleExecutor {
	return LifecycleExecutor{repository: repository, archives: archives}
}

func (LifecycleExecutor) Owner(context.Context) string { return "agent" }

func (e LifecycleExecutor) Preview(ctx context.Context, tenantID string, policy lifecyclemodel.PolicyVersion, now time.Time) (lifecyclecontract.CleanupPreview, error) {
	candidates, err := e.candidates(ctx, tenantID, policy.Policy, now, 0)
	if err != nil {
		return lifecyclecontract.CleanupPreview{}, err
	}
	result := lifecyclecontract.CleanupPreview{Rows: int64(len(candidates))}
	for _, candidate := range candidates {
		updated := lifecycleCandidateUpdatedAt(candidate)
		result.Bytes += int64(len(candidate.Payload))
		if result.OldestEligible.IsZero() || updated.Before(result.OldestEligible) {
			result.OldestEligible = updated
		}
	}
	return result, nil
}

func (e LifecycleExecutor) ProcessBatch(ctx context.Context, job lifecyclemodel.CleanupJob, policy lifecyclemodel.PolicyVersion, holds []lifecyclemodel.LegalHold, batchSize int) (lifecyclemodel.CleanupBatchResult, error) {
	if batchSize <= 0 {
		batchSize = 100
	}
	batchSize = min(batchSize, dataaccess.LifecycleBatchLimit)
	candidates, err := e.candidates(ctx, job.TenantID, policy.Policy, job.UpdatedAt, batchSize)
	if err != nil {
		return lifecyclemodel.CleanupBatchResult{}, err
	}
	result := lifecyclemodel.CleanupBatchResult{Done: len(candidates) < batchSize}
	if len(candidates) > 0 && !job.DryRun && e.archives == nil {
		result.Failed++
		return result, fmt.Errorf("Agent lifecycle archive writer is unavailable")
	}
	purge := make([]dataaccess.LifecycleDeleteCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		resourceID := candidate.ResourceID
		resourceType := candidate.ResourceType
		if resourceType == "" {
			resourceType = "agent.state"
		}
		result.Scanned++
		result.Checkpoint = resourceType + ":" + resourceID
		updated := lifecycleCandidateUpdatedAt(candidate)
		if result.OldestEligible.IsZero() || updated.Before(result.OldestEligible) {
			result.OldestEligible = updated
		}
		if agentLifecycleHeld(holds, resourceType, resourceID, job.UpdatedAt) {
			result.Skipped++
			continue
		}
		if job.DryRun {
			continue
		}
		raw := candidate.Payload
		if len(raw) == 0 {
			raw, err = json.Marshal(map[string]any{"tenant_id": job.TenantID, "kind": candidate.State.Kind, "state_key": candidate.State.Key, "user_id": candidate.State.UserID, "role_key": candidate.State.RoleKey, "payload_json": json.RawMessage(candidate.State.Payload), "updated_at": candidate.State.UpdatedAt})
			if err != nil {
				result.Failed++
				return result, fmt.Errorf("encode Agent lifecycle archive payload for %s: %w", resourceID, err)
			}
		}
		archived, archiveErr := e.archives.ArchivePayload(ctx, "agent", job, policy, resourceType, resourceID, raw)
		if archiveErr != nil {
			result.Failed++
			return result, fmt.Errorf("archive Agent lifecycle candidate %s:%s: %w", resourceType, resourceID, archiveErr)
		}
		if archived {
			result.Archived++
		}
		if job.Operation == lifecyclemodel.OperationArchive {
			continue
		}
		purge = append(purge, dataaccess.LifecycleDeleteCandidate{
			ResourceType: resourceType, ResourceID: resourceID, OwnerKey: candidate.OwnerKey, Revision: candidate.Revision,
			StateKind: candidate.State.Kind, StateKey: candidate.State.Key, StateUpdatedAt: candidate.State.UpdatedAt,
		})
	}
	if len(purge) == 0 {
		return result, nil
	}
	deleted, err := e.repository.DeleteLifecycleCandidates(ctx, job.TenantID, purge)
	if err != nil {
		result.Failed++
		return result, fmt.Errorf("delete Agent lifecycle candidate batch: %w", err)
	}
	if deleted < 0 || deleted > len(purge) {
		result.Failed++
		return result, fmt.Errorf("delete Agent lifecycle candidate batch returned invalid count %d for %d candidates", deleted, len(purge))
	}
	result.Purged += int64(deleted)
	return result, nil
}

func lifecycleCandidateUpdatedAt(candidate agentpersistence.LifecycleCandidate) time.Time {
	if !candidate.UpdatedAt.IsZero() {
		return candidate.UpdatedAt.UTC()
	}
	return time.Unix(0, candidate.State.UpdatedAt).UTC()
}

func (e LifecycleExecutor) candidates(ctx context.Context, tenantID string, policy lifecyclemodel.RetentionPolicy, now time.Time, limit int) ([]agentpersistence.LifecycleCandidate, error) {
	if e.repository == nil {
		return nil, fmt.Errorf("Agent lifecycle repository is unavailable")
	}
	return e.repository.ListLifecycleCandidates(ctx, tenantID, agentpersistence.LifecycleQuery{
		PolicyKey: policy.Key, Now: now, Retention: policy.DefaultRetention, StatusRetention: policy.StatusRetention, Limit: limit,
	})
}

func agentLifecycleHeld(holds []lifecyclemodel.LegalHold, resourceType, resourceID string, now time.Time) bool {
	for _, hold := range holds {
		if now.Before(hold.StartsAt) || (hold.EndsAt != nil && !now.Before(*hold.EndsAt)) {
			continue
		}
		if (hold.Owner == "" || hold.Owner == "agent") && (hold.ResourceType == "" || hold.ResourceType == resourceType) && (hold.ResourceID == "" || hold.ResourceID == resourceID) {
			return true
		}
	}
	return false
}
