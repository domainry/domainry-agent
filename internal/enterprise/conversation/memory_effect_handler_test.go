package conversation

import (
	"context"
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

type memoryEffectHostFixture struct {
	authorizations int
	submissions    int
	failure        error
}

func (host *memoryEffectHostFixture) AuthorizeConversationMemoryEffect(context.Context, MemoryEffectRequest) (MemoryEffectAuthorization, error) {
	host.authorizations++
	return MemoryEffectAuthorization{Allowed: true}, nil
}

func (host *memoryEffectHostFixture) SubmitConversationMemoryCandidates(_ context.Context, request MemoryEffectRequest) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	host.submissions++
	if host.failure != nil {
		return nil, host.failure
	}
	return []agentsdk.AgentMemoryCandidateReceipt{{CandidateID: request.Candidates[0].ID, Disposition: agentsdk.AgentMemoryCandidateAutoApproved}}, nil
}

func memoryEffectTestRequest(t *testing.T, host MemoryEffectHost) (*memoryEffectHandler, harness.EffectRequest) {
	t.Helper()
	handlerValue, err := NewMemoryEffectHandler(host)
	if err != nil {
		t.Fatal(err)
	}
	request := MemoryEffectRequest{
		Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		ConversationID: "conversation", RunID: "run",
		Context:    agentsdk.MemoryContextRequest{Consumer: agentsdk.AgentMemoryConsumerConversation, TenantID: "tenant", UserID: "user", ConversationID: "conversation", RunID: "run"},
		Candidates: []agentsdk.AgentMemoryCandidate{{ID: "candidate", Kind: "user_preference", Scope: "tenant", Title: "Style", Content: "Be concise"}},
	}
	effect, err := NewMemoryEffectRequest("memory-effect", "memory:run", request)
	if err != nil {
		t.Fatal(err)
	}
	return handlerValue.(*memoryEffectHandler), effect
}

func TestMemoryEffectPersistsPlanBeforeSubmissionAndReauthorizes(t *testing.T) {
	host := &memoryEffectHostFixture{}
	handler, effect := memoryEffectTestRequest(t, host)
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	if host.authorizations != 1 || host.submissions != 0 {
		t.Fatalf("Prepare crossed delivery boundary authorizations=%d submissions=%d", host.authorizations, host.submissions)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := DecodeMemoryEffectResult(result)
	if err != nil || len(receipts) != 1 || receipts[0].CandidateID != "candidate" || host.authorizations != 2 || host.submissions != 1 {
		t.Fatalf("Memory Effect receipts=%+v authorizations=%d submissions=%d err=%v", receipts, host.authorizations, host.submissions, err)
	}
}

func TestMemoryEffectPreservesSinkFailureCause(t *testing.T) {
	cause := errors.New("memory sink unavailable")
	host := &memoryEffectHostFixture{failure: cause}
	handler, effect := memoryEffectTestRequest(t, host)
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = handler.Execute(t.Context(), prepared); !errors.Is(err, cause) {
		t.Fatalf("Memory Effect swallowed sink cause: %v", err)
	}
}
