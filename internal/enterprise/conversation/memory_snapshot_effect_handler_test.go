package conversation

import (
	"context"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/harness"
)

type memorySnapshotEffectHostFixture struct {
	authorizations int
	resolutions    int
}

func (host *memorySnapshotEffectHostFixture) AuthorizeConversationMemorySnapshotEffect(context.Context, MemorySnapshotEffectRequest) (MemorySnapshotEffectAuthorization, error) {
	host.authorizations++
	return MemorySnapshotEffectAuthorization{Allowed: true}, nil
}

func (host *memorySnapshotEffectHostFixture) ResolveConversationMemorySnapshot(_ context.Context, request MemorySnapshotEffectRequest) (agentsdk.MemoryContextSnapshot, error) {
	host.resolutions++
	snapshot, err := harness.NewMemorySnapshot(
		request.Context.Consumer, request.AttemptID, harness.NewDigest([]byte(request.Context.Query)), nil, nil, nil,
		request.FrozenAt, request.Context.TenantID+"\x00"+request.Context.RunID,
	)
	if err != nil {
		return agentsdk.MemoryContextSnapshot{}, err
	}
	return enterprisememory.ToSDKSnapshot(snapshot), nil
}

func TestMemorySnapshotEffectFreezesSnapshotReceiptBeforeModelUse(t *testing.T) {
	host := &memorySnapshotEffectHostFixture{}
	handlerValue, err := NewMemorySnapshotEffectHandler(host)
	if err != nil {
		t.Fatal(err)
	}
	handler := handlerValue.(*memorySnapshotEffectHandler)
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	request := MemorySnapshotEffectRequest{
		Authority: authority, ConversationID: "conversation", RunID: "run", RunAttempt: 1, AttemptID: "run:attempt:1", FrozenAt: time.Now().UTC().UnixMilli(),
		Context: agentsdk.MemoryContextRequest{
			Consumer: agentsdk.AgentMemoryConsumerConversation, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID,
			ConversationID: "conversation", RunID: "run", Query: "remembered preference",
			Policy: agentsdk.AgentMemoryPolicy{ContractVersion: agentsdk.AgentMemoryPolicyVersion, Enabled: true, ReferenceSaved: true, RetrievalMode: agentsdk.AgentMemoryRetrievalLexical, CandidateMode: agentsdk.AgentMemoryCandidateDisabled},
		},
	}
	effect, err := NewMemorySnapshotEffectRequest("memory-snapshot", "memory-snapshot:run:1", request)
	if err != nil {
		t.Fatal(err)
	}
	if effect.Operation == nil || effect.Operation.Scope() != memorySnapshotEffectOperationScope || effect.Operation.Kind() != memorySnapshotEffectOperationKind || effect.Operation.RunAttempt() != 1 || effect.Operation.Step() != -1 || effect.Operation.Attempt() != 1 {
		t.Fatalf("Memory snapshot operation coordinate=%+v", effect.Operation)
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
	if host.authorizations != 2 || host.resolutions != 1 || snapshot.ID == "" || snapshot.ContentHash == "" || snapshot.Consumer != agentsdk.AgentMemoryConsumerConversation {
		t.Fatalf("authorizations=%d resolutions=%d snapshot=%+v", host.authorizations, host.resolutions, snapshot)
	}
}
