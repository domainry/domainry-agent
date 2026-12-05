package task

import (
	"context"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/harness"
)

type taskMemorySnapshotResolverStub struct {
	calls int
}

func (resolver *taskMemorySnapshotResolverStub) ResolveTaskMemorySnapshot(_ context.Context, reference ProviderEffectReference, _ modulehost.TaskAuthorization, attemptID string, frozenAt int64) (*agentsdk.MemoryContextSnapshot, error) {
	resolver.calls++
	snapshot, err := harness.NewMemorySnapshot(
		agentsdk.AgentMemoryConsumerTask, attemptID, harness.NewDigest([]byte("task-memory-query")), nil, nil, nil,
		frozenAt, reference.TenantID+"\x00"+reference.TaskRunID,
	)
	if err != nil {
		return nil, err
	}
	value := enterprisememory.ToSDKSnapshot(snapshot)
	return &value, nil
}

func TestTaskMemorySnapshotEffectSettlesBeforeProviderEffect(t *testing.T) {
	reference, authorization, _ := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization}
	resolver := &taskMemorySnapshotResolverStub{}
	handlerValue, err := NewMemorySnapshotEffectHandler(host, resolver)
	if err != nil {
		t.Fatal(err)
	}
	handler := handlerValue.(*memorySnapshotEffectHandler)
	request := MemorySnapshotEffectRequest{Reference: reference, AttemptID: "task-run-1:attempt:1", FrozenAt: time.Now().UTC().UnixMilli()}
	effect, err := NewMemorySnapshotEffectRequest("task-memory-snapshot", "task-memory:run:1", request)
	if err != nil {
		t.Fatal(err)
	}
	if effect.Operation == nil || effect.Operation.Scope() != memorySnapshotOperationScope || effect.Operation.Kind() != memorySnapshotOperationKind || effect.Operation.RunAttempt() != 1 || effect.Operation.Step() != 0 || effect.Operation.Attempt() != 1 {
		t.Fatalf("Task Memory operation coordinate=%+v", effect.Operation)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := DecodeMemorySnapshotEffectResult(result, request.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if host.authorizeCalls != 2 || resolver.calls != 1 || snapshot == nil || snapshot.ID == "" || snapshot.ContentHash == "" {
		t.Fatalf("authorizations=%d resolutions=%d snapshot=%+v", host.authorizeCalls, resolver.calls, snapshot)
	}
}
