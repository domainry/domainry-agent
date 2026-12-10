package application

import (
	"context"
	"errors"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/harness"
)

type conversationMemoryPolicyFailureRepository struct {
	persistence.ConversationRepository
	err error
}

type conversationMemoryRecoveryRepository struct {
	persistence.ConversationRepository
	delivery  persistence.ConversationMemoryCandidateDelivery
	recorded  []sdk.AgentMemoryCandidateReceipt
	sinkCalls int
}

func (repository *conversationMemoryRecoveryRepository) Get(context.Context, string, sdk.ConversationAuthority) (sdk.Conversation, error) {
	return sdk.Conversation{ID: repository.delivery.Run.ConversationID, MemoryEnabled: true}, nil
}

func (repository *conversationMemoryRecoveryRepository) PendingConversationMemoryCandidateDeliveries(context.Context, string, int) ([]persistence.ConversationMemoryCandidateDelivery, error) {
	if len(repository.recorded) != 0 {
		return nil, nil
	}
	return []persistence.ConversationMemoryCandidateDelivery{repository.delivery}, nil
}

func (repository *conversationMemoryRecoveryRepository) RecordConversationMemoryCandidateReceipts(_ context.Context, _, _ string, receipts []sdk.AgentMemoryCandidateReceipt, _ sdk.ConversationAuthority) (sdk.ConversationRun, error) {
	repository.recorded = append([]sdk.AgentMemoryCandidateReceipt(nil), receipts...)
	return repository.delivery.Run, nil
}

func (*conversationMemoryRecoveryRepository) Memories(context.Context, sdk.ConversationAuthority) ([]sdk.ConversationMemory, error) {
	return nil, nil
}

func (*conversationMemoryRecoveryRepository) RecallMemories(context.Context, enterprisememory.PersonalRecallQuery, sdk.ConversationAuthority) ([]sdk.ConversationMemory, error) {
	return nil, nil
}

func (repository *conversationMemoryRecoveryRepository) WriteMemory(_ context.Context, write sdk.ConversationMemoryWrite, _ sdk.ConversationAuthority) (sdk.ConversationMemory, error) {
	repository.sinkCalls++
	return sdk.ConversationMemory{ID: write.ID, Revision: 1}, nil
}

func (repository *conversationMemoryRecoveryRepository) WriteMemoryCandidates(_ context.Context, writes []sdk.ConversationMemoryWrite, _ sdk.ConversationAuthority) ([]sdk.ConversationMemory, error) {
	repository.sinkCalls++
	out := make([]sdk.ConversationMemory, len(writes))
	for index, write := range writes {
		out[index] = sdk.ConversationMemory{ID: write.ID, Revision: 1}
	}
	return out, nil
}

func (r conversationMemoryPolicyFailureRepository) Get(context.Context, string, sdk.ConversationAuthority) (sdk.Conversation, error) {
	return sdk.Conversation{}, r.err
}

func TestConversationMemoryCandidateUpdateReturnsPolicyReadFailure(t *testing.T) {
	want := errors.New("policy store unavailable")
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: conversationMemoryPolicyFailureRepository{err: want}}})
	claim := persistence.ConversationClaim{
		Authority: sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Run:       sdk.ConversationRun{ID: "run", ConversationID: "conversation"},
	}
	result := sdk.ConversationModelResult{Content: "completed answer"}
	err := service.updateConversationMemory(t.Context(), claim, sdk.ConversationModelRequest{}, &result)
	if !errors.Is(err, want) || err == want {
		t.Fatalf("memory policy error was swallowed or lost context: %v", err)
	}
}

func TestConversationMemoryCandidateRecoveryOnlySettlesTerminalReceipts(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	candidate := sdk.AgentMemoryCandidate{
		ID: "candidate-1", Kind: sdk.ConversationMemoryKindUserPreference, Scope: sdk.ConversationMemoryScopeTenant,
		Title: "Style", Content: "Prefer concise answers", Confidence: 1,
		Source: sdk.AgentMemorySource{ProviderKey: "conversation", SourceID: "run-1"},
	}
	run := sdk.ConversationRun{
		ID: "run-1", ConversationID: "conversation-1", Status: "completed",
		Memory: &sdk.AgentMemoryEvidence{Candidates: []sdk.AgentMemoryCandidate{candidate}},
	}
	repository := &conversationMemoryRecoveryRepository{delivery: persistence.ConversationMemoryCandidateDelivery{Run: run, Authority: authority}}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repository, runtimeID: authority.RuntimeID}})
	worked, err := service.recoverConversationMemoryCandidates(t.Context())
	if err == nil || worked || repository.sinkCalls != 0 || len(repository.recorded) != 0 {
		t.Fatalf("worked=%v calls=%d receipts=%+v err=%v", worked, repository.sinkCalls, repository.recorded, err)
	}
	if run.Status != "completed" || run.Memory.CandidateReceipts != nil {
		t.Fatalf("recovery mutated the completed answer projection: %+v", run)
	}
}

func TestConversationMemoryCandidateRecoveryRestoresSettledEffectReceipt(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	candidate := sdk.AgentMemoryCandidate{
		ID: "candidate-1", Kind: sdk.ConversationMemoryKindUserPreference, Scope: sdk.ConversationMemoryScopeTenant,
		Title: "Style", Content: "Prefer concise answers", Confidence: 1,
		Source: sdk.AgentMemorySource{ProviderKey: "conversation", SourceID: "run-1"},
	}
	runID := "run-1"
	effectID := conversationMemoryCandidateEffectID(runID)
	request, err := enterpriseconversation.NewMemoryEffectRequest(effectID, "conversation-memory:run-1", enterpriseconversation.MemoryEffectRequest{
		Authority: authority, ConversationID: "conversation-1", RunID: runID,
		Context:    sdk.MemoryContextRequest{Consumer: sdk.AgentMemoryConsumerConversation, ConversationID: "conversation-1", RunID: runID},
		Candidates: []sdk.AgentMemoryCandidate{candidate},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := sdk.AgentMemoryCandidateReceipt{CandidateID: candidate.ID, Disposition: sdk.AgentMemoryCandidateAutoApproved, MemoryID: "memory-1", Revision: "1"}
	result, err := harness.FreezeInputSnapshot("enterprise.conversation.memory-candidates-receipt", 1, map[string]any{"receipts": []sdk.AgentMemoryCandidateReceipt{want}})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	state, err := harness.NewState(harness.RunID(runID))
	if err != nil {
		t.Fatal(err)
	}
	advance := func(signal harness.Signal) {
		decision, advanceErr := kernel.Advance(state, signal)
		if advanceErr != nil {
			t.Fatal(advanceErr)
		}
		state = decision.Transition.After
	}
	advance(harness.StartSignal{Sequence: 1, OccurredAt: 1})
	advance(harness.DispatchSignal{Sequence: 2, OccurredAt: 2, Requests: []harness.EffectRequest{request}})
	advance(harness.EffectStartedSignal{Sequence: 3, OccurredAt: 3, EffectID: effectID})
	advance(harness.EffectSettledSignal{Sequence: 4, OccurredAt: 4, EffectID: effectID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt})
	receipts, err := restoreConversationMemoryCandidateEffect(state, effectID, []sdk.AgentMemoryCandidate{candidate})
	if err != nil || len(receipts) != 1 || receipts[0] != want {
		t.Fatalf("receipts=%+v err=%v", receipts, err)
	}
}

func TestConversationMemoryRetrievalPreferenceSupportsLexicalSwitch(t *testing.T) {
	if !validConversationMemoryPreference(true, sdk.AgentMemoryPreference{RetrievalMode: sdk.AgentMemoryRetrievalLexical}) {
		t.Fatal("enabled conversation rejected lexical retrieval")
	}
	if validConversationMemoryPreference(false, sdk.AgentMemoryPreference{RetrievalMode: sdk.AgentMemoryRetrievalLexical}) {
		t.Fatal("disabled conversation accepted a retrieval preference")
	}
	if validConversationMemoryPreference(true, sdk.AgentMemoryPreference{Mode: sdk.AgentMemoryPreferenceDisabled, RetrievalMode: sdk.AgentMemoryRetrievalHybrid}) {
		t.Fatal("disabled memory preference accepted a retrieval mode")
	}
}

func TestMemorySnapshotRespectsLifecycleScopeQueryAndBounds(t *testing.T) {
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	memory := func(id, kind, scope, scopeID, title, content string, topics ...string) sdk.MemoryContextItem {
		return sdk.MemoryContextItem{
			ID: id, ProviderKey: sdk.AgentMemoryProviderPersonal, Revision: "1", Kind: kind, Scope: scope, ScopeID: scopeID,
			Title: title, Content: content, AppliesTo: topics, Status: sdk.AgentMemoryStatusActive,
			Source: sdk.AgentMemorySource{ProviderKey: sdk.AgentMemoryProviderPersonal, SourceID: id}, UpdatedAt: now,
		}
	}
	items := []sdk.MemoryContextItem{
		memory("global-style", sdk.ConversationMemoryKindUserPreference, sdk.ConversationMemoryScopeTenant, "", "表达偏好", "先写结论"),
		memory("project-go", sdk.ConversationMemoryKindProjectFact, sdk.ConversationMemoryScopeTenant, "", "Agent 技术栈", "服务使用 Go", "Agent 架构"),
		memory("project-finance", sdk.ConversationMemoryKindProjectFact, sdk.ConversationMemoryScopeTenant, "", "财务系统", "使用 Java", "财务"),
		memory("conversation-current", sdk.ConversationMemoryKindTaskContext, sdk.ConversationMemoryScopeConversation, "conversation-a", "本次约束", "检查 Agent 架构时不要修改 API"),
		memory("conversation-other", sdk.ConversationMemoryKindTaskContext, sdk.ConversationMemoryScopeConversation, "conversation-b", "其他会话", "私有资料"),
		memory("task-current", sdk.ConversationMemoryKindTaskContext, sdk.ConversationMemoryScopeTask, "task-a", "交付范围", "Agent 架构只生成报告"),
		memory("task-other", sdk.ConversationMemoryKindTaskContext, sdk.ConversationMemoryScopeTask, "task-b", "其他任务", "私有资料"),
	}
	items[1].UpdatedAt = now.Add(time.Minute)
	items[6].Status = sdk.AgentMemoryStatusRetracted
	request := sdk.MemoryContextRequest{
		Consumer: sdk.AgentMemoryConsumerConversation, TenantID: "tenant-a", UserID: "user-a", ConversationID: "conversation-a", TaskID: "task-a", RunID: "run-a",
		Query: "继续检查 Agent 架构并生成报告", Policy: sdk.AgentMemoryPolicy{Enabled: true, ReferenceSaved: true, RetrievalMode: sdk.AgentMemoryRetrievalHybrid, MaxItems: 8, MaxBytes: 4096},
	}
	snapshot, err := BuildMemoryContextSnapshotForEvaluation(t.Context(), request, []sdk.MemoryContextResult{{ProviderKey: sdk.AgentMemoryProviderPersonal, Revision: "provider-1", Items: items}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"task-current", "conversation-current", "project-go", "global-style"}
	if len(snapshot.Items) != len(want) {
		t.Fatalf("selected %d memories: %+v", len(snapshot.Items), snapshot.Items)
	}
	for index, id := range want {
		if snapshot.Items[index].ID != id {
			t.Fatalf("memory %d=%s want %s", index, snapshot.Items[index].ID, id)
		}
	}
	request.Policy.MaxItems, request.Policy.MaxBytes = 1, 1024
	bounded, err := BuildMemoryContextSnapshotForEvaluation(t.Context(), request, []sdk.MemoryContextResult{{ProviderKey: sdk.AgentMemoryProviderPersonal, Revision: "provider-1", Items: items}}, nil, now)
	if err != nil || len(bounded.Items) != 1 {
		t.Fatalf("memory context budget was not enforced: items=%d err=%v", len(bounded.Items), err)
	}
}

func TestMemoryDefaultsAndLiteralSearch(t *testing.T) {
	memory := normalizeConversationMemory(sdk.ConversationMemory{ID: "preference", Title: "周报格式", Content: "按项目组织", Enabled: true})
	if memory.Kind != sdk.ConversationMemoryKindUserPreference || memory.Scope.Kind != sdk.ConversationMemoryScopeTenant || memory.AppliesTo == nil || !memoryLiteralMatch(memory, "项目") {
		t.Fatalf("memory was not normalized: %+v", memory)
	}
}

func TestMemorySummaryRespectsProjectOnlyAndManagementVisibility(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	memories := []sdk.ConversationMemory{
		{ID: "tenant", Kind: sdk.ConversationMemoryKindUserPreference, Title: "Style", Content: "Be concise", Enabled: true, Status: sdk.AgentMemoryStatusActive, Scope: sdk.ConversationMemoryScope{Kind: sdk.ConversationMemoryScopeTenant}, Revision: 1, UpdatedAt: now},
		{ID: "project", Kind: sdk.ConversationMemoryKindProjectFact, Title: "Runtime", Content: "Uses Go", Enabled: true, Status: sdk.AgentMemoryStatusActive, Scope: sdk.ConversationMemoryScope{Kind: sdk.ConversationMemoryScopeProject, ProjectID: "project-a"}, Revision: 2, UpdatedAt: now},
		{ID: "hidden", Kind: sdk.ConversationMemoryKindProjectFact, Title: "Hidden", Content: "Do not mention", Enabled: true, Status: sdk.AgentMemoryStatusActive, DoNotMention: true, Scope: sdk.ConversationMemoryScope{Kind: sdk.ConversationMemoryScopeProject, ProjectID: "project-a"}, Revision: 1, UpdatedAt: now},
	}
	summary := buildAgentMemorySummary(memories, "project-a", "conversation", "", true, false, false, now)
	if summary.ItemCount != 1 || len(summary.Groups) != 1 || summary.Groups[0].Items[0].MemoryID != "project" || summary.Groups[0].Items[0].ScopeID != "project-a" {
		t.Fatalf("project summary=%+v", summary)
	}
	managed := buildAgentMemorySummary(memories, "project-a", "conversation", "", true, false, true, now)
	if managed.ItemCount != 2 || managed.Revision == summary.Revision {
		t.Fatalf("managed project summary=%+v", managed)
	}
}
