package application

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentstate "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	lifecyclecontract "github.com/domainry/domainry-lifecycle-sdk/contract"
	lifecyclemodel "github.com/domainry/domainry-lifecycle-sdk/model"
)

type lifecycleRepositoryStub struct {
	candidates  []agentpersistence.LifecycleCandidate
	query       agentpersistence.LifecycleQuery
	deleted     []dataaccess.LifecycleDeleteCandidate
	deleteCalls int
	deleteErr   error
}

func (s *lifecycleRepositoryStub) ListLifecycleCandidates(_ context.Context, _ string, query agentpersistence.LifecycleQuery) ([]agentpersistence.LifecycleCandidate, error) {
	s.query = query
	values := s.candidates
	if query.Limit > 0 && len(values) > query.Limit {
		values = values[:query.Limit]
	}
	return append([]agentpersistence.LifecycleCandidate(nil), values...), nil
}
func (s *lifecycleRepositoryStub) DeleteLifecycleCandidates(_ context.Context, _ string, values []dataaccess.LifecycleDeleteCandidate) (int, error) {
	s.deleteCalls++
	if s.deleteErr != nil {
		return 0, s.deleteErr
	}
	s.deleted = append(s.deleted, values...)
	return len(values), nil
}

func TestLifecycleExecutorPurgesCollectionsWithOneBatchCall(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("candidates_%d", size), func(t *testing.T) {
			candidates := make([]agentpersistence.LifecycleCandidate, size)
			for index := range candidates {
				candidates[index] = agentpersistence.LifecycleCandidate{
					State:      agentstate.AgentStateRecord{Kind: "session", Key: fmt.Sprintf("session-%03d", index), UpdatedAt: now.Add(-time.Hour).UnixNano()},
					ResourceID: fmt.Sprintf("session:session-%03d", index), Payload: []byte(`{"archived":true}`),
				}
			}
			repository := &lifecycleRepositoryStub{candidates: candidates}
			executor := NewLifecycleExecutor(repository, &lifecycleArchiveStub{})
			result, err := executor.ProcessBatch(t.Context(), lifecyclemodel.CleanupJob{TenantID: "tenant-1", Operation: lifecyclemodel.OperationPurge, UpdatedAt: now}, lifecyclemodel.PolicyVersion{Policy: lifecyclemodel.RetentionPolicy{Key: "agent.dialog.v1", DefaultRetention: time.Hour}}, nil, size)
			if err != nil {
				t.Fatal(err)
			}
			if result.Scanned != int64(size) || result.Purged != int64(size) || repository.deleteCalls != 1 || len(repository.deleted) != size {
				t.Fatalf("size=%d result=%+v batch_calls=%d deleted=%d", size, result, repository.deleteCalls, len(repository.deleted))
			}
		})
	}
}

func TestLifecycleExecutorPreservesBatchDeleteCause(t *testing.T) {
	cause := errors.New("delete batch unavailable")
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	repository := &lifecycleRepositoryStub{candidates: []agentpersistence.LifecycleCandidate{{
		State: agentstate.AgentStateRecord{Kind: "session", Key: "session-1", UpdatedAt: now.Add(-time.Hour).UnixNano()}, ResourceID: "session:session-1", Payload: []byte(`{"archived":true}`),
	}}, deleteErr: cause}
	executor := NewLifecycleExecutor(repository, &lifecycleArchiveStub{})
	result, err := executor.ProcessBatch(t.Context(), lifecyclemodel.CleanupJob{TenantID: "tenant-1", Operation: lifecyclemodel.OperationPurge, UpdatedAt: now}, lifecyclemodel.PolicyVersion{Policy: lifecyclemodel.RetentionPolicy{Key: "agent.dialog.v1", DefaultRetention: time.Hour}}, nil, 100)
	if !errors.Is(err, cause) || result.Failed != 1 || repository.deleteCalls != 1 {
		t.Fatalf("result=%+v err=%v batch_calls=%d", result, err, repository.deleteCalls)
	}
}

type lifecycleArchiveStub struct {
	owner, resourceType, resourceID string
}

func (s *lifecycleArchiveStub) ArchivePayload(_ context.Context, owner string, _ lifecyclemodel.CleanupJob, _ lifecyclemodel.PolicyVersion, resourceType, resourceID string, _ []byte) (bool, error) {
	s.owner, s.resourceType, s.resourceID = owner, resourceType, resourceID
	return true, nil
}

func TestLifecycleExecutorOwnsPreviewArchiveAndPurge(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	repository := &lifecycleRepositoryStub{candidates: []agentpersistence.LifecycleCandidate{{
		State: agentstate.AgentStateRecord{Kind: "session", Key: "session-1", UpdatedAt: now.Add(-2 * time.Hour).UnixNano()}, ResourceID: "session:session-1",
	}}}
	archives := &lifecycleArchiveStub{}
	executor := NewLifecycleExecutor(repository, archives)
	var _ lifecyclecontract.OwnerLifecycleExecutor = executor
	if owner := executor.Owner(t.Context()); owner != "agent" {
		t.Fatalf("owner=%q", owner)
	}
	policy := lifecyclemodel.PolicyVersion{Policy: lifecyclemodel.RetentionPolicy{Key: "agent.dialog.v1", DefaultRetention: time.Hour}}
	preview, err := executor.Preview(t.Context(), "tenant-1", policy, now)
	if err != nil || preview.Rows != 1 || !preview.OldestEligible.Equal(now.Add(-2*time.Hour)) {
		t.Fatalf("preview=%#v err=%v", preview, err)
	}
	job := lifecyclemodel.CleanupJob{TenantID: "tenant-1", Operation: lifecyclemodel.OperationPurge, UpdatedAt: now}
	result, err := executor.ProcessBatch(t.Context(), job, policy, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	if result.Scanned != 1 || result.Archived != 1 || result.Purged != 1 || len(repository.deleted) != 1 || repository.deleteCalls != 1 {
		t.Fatalf("result=%#v deleted=%d batch_calls=%d", result, len(repository.deleted), repository.deleteCalls)
	}
	if archives.owner != "agent" || archives.resourceType != "agent.state" || archives.resourceID != "session:session-1" {
		t.Fatalf("archive=%#v", archives)
	}
	if repository.query.PolicyKey != "agent.dialog.v1" || repository.query.Retention != time.Hour {
		t.Fatalf("query=%#v", repository.query)
	}
}
