package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/artifactkernel"
	agentserver "github.com/domainry/domainry-agent/internal/transport/http/saas"
	agentmodule "github.com/domainry/domainry-agent/module"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	"github.com/domainry/domainry-foundation/modulehttp"
	identitysdk "github.com/domainry/domainry-identity-sdk"
)

type conversationModelFunc func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error)

func (f conversationModelFunc) GenerateConversation(ctx context.Context, r agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return f(ctx, r)
}

func conversationSemanticModelMessages(messages []agentsdk.ConversationModelMessage) []agentsdk.ConversationModelMessage {
	out := make([]agentsdk.ConversationModelMessage, 0, len(messages))
	for _, message := range messages {
		if message.Role == "system" && strings.Contains(message.Content, "domainry-provider-cache-scope:v1:") {
			continue
		}
		out = append(out, message)
	}
	return out
}

type conversationStreamingModelFunc func(context.Context, agentsdk.ConversationModelRequest, func(string) error) (agentsdk.ConversationModelResult, error)

func (f conversationStreamingModelFunc) GenerateConversation(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected summary request")
}
func (f conversationStreamingModelFunc) StreamConversation(ctx context.Context, in agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
	return f(ctx, in, emit)
}

type conversationRecallRanker struct {
	mu    sync.Mutex
	calls int
}

func (r *conversationRecallRanker) RankMemoryContext(_ context.Context, request agentsdk.MemoryContextRankRequest) (agentsdk.MemoryContextRankResult, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	scores := make([]agentsdk.MemoryContextRankScore, 0, len(request.Items))
	for _, item := range request.Items {
		relevance := 0.05
		if strings.Contains(item.Content, "RETRIEVE-77") {
			relevance = 0.99
		}
		scores = append(scores, agentsdk.MemoryContextRankScore{ProviderKey: item.ProviderKey, MemoryID: item.ID, Revision: item.Revision, Relevance: relevance})
	}
	return agentsdk.MemoryContextRankResult{Ranker: "recall-fixture", Scores: scores}, nil
}

func (r *conversationRecallRanker) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}
func conversationAuthority() agentsdk.ConversationAuthority {
	return agentsdk.ConversationAuthority{Known: true, RuntimeID: "conversation-runtime", TenantID: "tenant", UserID: "user"}
}
func conversationOptions() agentapplication.ConversationOptions {
	return agentapplication.ConversationOptions{ContextBytes: 8192, MaxInputBytes: 512, MaxOutputBytes: 512, SummaryBytes: 512, Workers: 1, Lease: 300 * time.Millisecond, Poll: 10 * time.Millisecond, RunTimeout: 5 * time.Second}
}
func conversationRepository(t *testing.T) *agentstore.ConversationStore {
	return conversationRepositoryWithArtifactContent(t, nil)
}

func conversationRepositoryWithArtifactContent(t *testing.T, wrap func(sharedartifact.ContentStore) sharedartifact.ContentStore) *agentstore.ConversationStore {
	db := openSQLite(t, "conversation")
	if err := agentinfra.EnsureSchema(t.Context(), db, "sqlite", ""); err != nil {
		t.Fatal(err)
	}
	renderer, err := agentinfra.Renderer("sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := agentinfra.NewAgentStore(db, renderer, "sqlite", "conversation-test")
	if err != nil {
		t.Fatal(err)
	}
	migration, err := sharedartifact.SchemaMigrationForDialect(renderer)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range migration.Statements {
		if _, err = db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	content, err := artifactkernel.NewContentFiles(filepath.Join(t.TempDir(), "shared-artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = content.Close() })
	contentStore := sharedartifact.ContentStore(content)
	if wrap != nil {
		contentStore = wrap(contentStore)
	}
	if err = store.BindArtifactPersistence(sharedartifact.NewSQLStore(db, renderer), contentStore, content); err != nil {
		t.Fatal(err)
	}
	return assembleConversationRepository(t, store)
}

func assembleConversationRepository(t *testing.T, store *agentstore.Store) *agentstore.ConversationStore {
	t.Helper()
	repository := agentstore.NewConversationStore(store)
	projectors, err := agentstore.ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatal(err)
	}
	return repository
}

func assembleTaskRepositories(t *testing.T, store *agentstore.Store) *agentstore.Repositories {
	t.Helper()
	repositories := agentstore.NewRepositories(store)
	projectors, err := agentstore.TaskHarnessProjectionHandlers(repositories.TaskRunStore())
	if err != nil {
		t.Fatal(err)
	}
	if err = repositories.TaskRunStore().BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatal(err)
	}
	return repositories
}
func waitConversation(t *testing.T, s agentsdk.ConversationService, id, run string) agentsdk.ConversationRun {
	t.Helper()
	// Multi-step recovery runs can cross several model, tool, compaction, and
	// durable projection boundaries. Race instrumentation makes each boundary
	// materially slower, so keep the test wait bounded without confusing a
	// still-progressing run with a product timeout.
	deadline := time.Now().Add(15 * time.Second)
	var last agentsdk.ConversationRun
	for time.Now().Before(deadline) {
		r, err := s.Run(t.Context(), id, run, conversationAuthority())
		if err != nil {
			t.Fatal(err)
		}
		last = r
		if r.Terminal() {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("conversation did not finish: %+v", last)
	return agentsdk.ConversationRun{}
}

func TestAutomaticMemorySourceIsTrustedAndCorrectionsRemainAuditable(t *testing.T) {
	repo := conversationRepository(t)
	authority := conversationAuthority()
	created, err := repo.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{
		ID: "automatic-preference", Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Response style", Content: "Be concise",
		Status: agentsdk.AgentMemoryStatusCandidate, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}, Confidence: 0.9,
		Source: &agentsdk.ConversationMemorySource{Kind: "automatic_candidate", ProviderKey: "conversation", SourceID: "run-source", SourceRevision: "1", URI: "conversation://source", CapturedAt: time.Now().UTC()},
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	service, err := agentapplication.NewConversationService(t.Context(), repo, nil, authority.RuntimeID, conversationOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })

	suppressed, err := service.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{
		ID: created.ID, Kind: created.Kind, Title: created.Title, Content: created.Content, Enabled: created.Enabled, Status: created.Status, DoNotMention: true,
		Scope: created.Scope, Confidence: created.Confidence, ExpectedRevision: created.Revision,
	}, authority)
	if err != nil || suppressed.Source == nil || suppressed.Source.Kind != "automatic_candidate" || suppressed.Source.ProviderKey != "conversation" || suppressed.Source.SourceID != "run-source" {
		t.Fatalf("automatic provenance was not preserved: %+v err=%v", suppressed, err)
	}
	corrected, err := service.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{
		ID: suppressed.ID, Kind: suppressed.Kind, Title: suppressed.Title, Content: "Use concise Chinese", Enabled: true, Status: agentsdk.AgentMemoryStatusActive,
		DoNotMention: suppressed.DoNotMention, Scope: suppressed.Scope, Confidence: 1, CorrectionReason: "User corrected the preference", ExpectedRevision: suppressed.Revision,
	}, authority)
	if err != nil || corrected.Source == nil || corrected.Source.Kind != "user_correction" || corrected.Source.ProviderKey != "" || corrected.Correction == nil || corrected.Correction.PreviousRevision != suppressed.Revision {
		t.Fatalf("user correction provenance was not recorded: %+v err=%v", corrected, err)
	}
}

func TestConversationCompactionMemoryAndOriginalHistory(t *testing.T) {
	repo := conversationRepository(t)
	var mu sync.Mutex
	requests := []agentsdk.ConversationModelRequest{}
	model := conversationModelFunc(func(_ context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		mu.Lock()
		requests = append(requests, in)
		mu.Unlock()
		raw, _ := json.Marshal(in.Messages)
		if len(raw) > 8192 {
			return agentsdk.ConversationModelResult{}, fmt.Errorf("unbounded context: %d", len(raw))
		}
		if in.Purpose == "memory" {
			return agentsdk.ConversationModelResult{Content: `{"candidates":[]}`, Model: "fake"}, nil
		}
		if in.Purpose == "summary" {
			return agentsdk.ConversationModelResult{Content: `{"handoff":"项目代号 ALPHA-42，继续处理。","retain_ids":[],"updates":[]}`, Model: "fake"}, nil
		}
		return agentsdk.ConversationModelResult{Content: strings.Repeat("r", 280), Model: "fake"}, nil
	})
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, conversationOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	memory, err := service.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{ID: "preference", Title: "语言", Content: "PREFERENCE_ONLY 用中文", Enabled: true}, a)
	if err != nil {
		t.Fatal(err)
	}
	c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "one", MemoryEnabled: true}, a)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 14; i++ {
		run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: fmt.Sprint("m", i), Message: fmt.Sprintf("项目代号 ALPHA-42 第%d轮 %s", i, strings.Repeat("u", 330))}, a)
		if err != nil {
			t.Fatal(err)
		}
		if result := waitConversation(t, service, c.ID, run.ID); result.Status != "completed" {
			t.Fatalf("round %d %+v", i, result)
		}
	}
	summary, err := repo.Summary(t.Context(), c.ID, a)
	if err != nil || summary.ID == "" || summary.ThroughSeq%2 != 0 {
		t.Fatalf("summary %+v %v", summary, err)
	}
	messages, err := service.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{}, a)
	if err != nil || len(messages.Items) != 28 || !strings.Contains(messages.Items[0].Content, "ALPHA-42") {
		t.Fatal("original history was lost", err)
	}
	forward, err := service.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{AfterSeq: 1, Limit: 2}, a)
	if err != nil || len(forward.Items) != 2 || forward.Items[0].Seq != 2 || forward.NextAfterSeq != 3 {
		t.Fatalf("forward page skipped messages: %+v %v", forward, err)
	}
	next, err := service.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{AfterSeq: forward.NextAfterSeq, Limit: 2}, a)
	if err != nil || len(next.Items) != 2 || next.Items[0].Seq != 4 {
		t.Fatalf("forward continuation %+v %v", next, err)
	}
	backward, err := service.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{Limit: 2}, a)
	if err != nil || len(backward.Items) != 2 || backward.Items[0].Seq != 27 || backward.NextBeforeSeq != 27 {
		t.Fatalf("backward page %+v %v", backward, err)
	}
	mu.Lock()
	replies := make([]agentsdk.ConversationModelRequest, 0, len(requests))
	for _, request := range requests {
		if request.Purpose == "reply" {
			replies = append(replies, request)
		}
	}
	last := replies[len(replies)-1]
	first := replies[0]
	mu.Unlock()
	firstMessages := conversationSemanticModelMessages(first.Messages)
	lastMessages := conversationSemanticModelMessages(last.Messages)
	if len(firstMessages) != 3 || !strings.Contains(firstMessages[1].Content, "PREFERENCE_ONLY") || !strings.Contains(lastMessages[2].Content, "ALPHA-42") {
		t.Fatalf("context missing memory or summary: first=%+v last=%+v", first, last)
	}
	// User memory is explicit and independent of per-conversation summaries.
	if err = service.DeleteMemory(t.Context(), memory.ID, memory.Revision, a); err != nil {
		t.Fatal(err)
	}
	fresh, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "fresh", MemoryEnabled: false}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), fresh.ID, agentsdk.ConversationSend{ClientMessageID: "fresh", Message: "new chat"}, a)
	if err != nil {
		t.Fatal(err)
	}
	waitConversation(t, service, fresh.ID, run.ID)
	mu.Lock()
	last = requests[len(requests)-1]
	mu.Unlock()
	lastMessages = conversationSemanticModelMessages(last.Messages)
	if len(lastMessages) != 2 || strings.Contains(lastMessages[0].Content, "PREFERENCE_ONLY") {
		t.Fatal("history leaked between conversations")
	}
}

func TestConversationCompactionAutomaticallyRecallsRelevantOriginalMessage(t *testing.T) {
	repo := conversationRepository(t)
	ranker := &conversationRecallRanker{}
	var mu sync.Mutex
	requests := []agentsdk.ConversationModelRequest{}
	model := conversationModelFunc(func(_ context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		mu.Lock()
		requests = append(requests, in)
		mu.Unlock()
		if in.Purpose == "summary" {
			if strings.Contains(in.Messages[0].Content, "broad historical recall") {
				return agentsdk.ConversationModelResult{Content: "Continue the current work without extra details.", Model: "recall-fixture"}, nil
			}
			return agentsdk.ConversationModelResult{Content: `{"handoff":"Continue the current work.","retain_ids":[],"updates":[]}`, Model: "recall-fixture"}, nil
		}
		return agentsdk.ConversationModelResult{Content: strings.Repeat("r", 280), Model: "recall-fixture"}, nil
	})
	options := conversationOptions()
	options.MemoryRanker = ranker
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "automatic-recall"}, a)
	if err != nil {
		t.Fatal(err)
	}
	send := func(index int, message string) {
		run, sendErr := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: fmt.Sprintf("recall-%d", index), Message: message}, a)
		if sendErr != nil {
			t.Fatal(sendErr)
		}
		if completed := waitConversation(t, service, conversation.ID, run.ID); completed.Status != "completed" {
			t.Fatalf("round %d failed: %+v", index, completed)
		}
	}
	send(0, "RETRIEVE-77 is the unresolved deployment task owned by Lin and blocked on security review. "+strings.Repeat("x", 300))
	for index := 1; index < 14; index++ {
		send(index, fmt.Sprintf("ordinary filler round %d %s", index, strings.Repeat("u", 330)))
	}
	summary, err := repo.Summary(t.Context(), conversation.ID, a)
	if err != nil || summary.ID == "" || summary.ThroughSeq < 2 {
		t.Fatalf("fixture did not compact the original task: %+v err=%v", summary, err)
	}
	send(14, "之前还有哪个未完成任务，负责人和阻塞项是什么？")
	mu.Lock()
	replies := []agentsdk.ConversationModelRequest{}
	for _, request := range requests {
		if request.Purpose == "reply" {
			replies = append(replies, request)
		}
	}
	last := replies[len(replies)-1]
	mu.Unlock()
	recalled := false
	for _, message := range last.Messages {
		if message.Role != agentharness.ContextDataRole {
			continue
		}
		var payload struct {
			Items []struct {
				Excerpt string `json:"content_excerpt"`
			} `json:"items"`
		}
		fragment, ok := conversationContextPayload(message.Content, "conversation_recall", &payload)
		if !ok || fragment.Kind() != agentharness.ContextKindDerived || fragment.Trust() != agentharness.ContextTrustUntrustedData || fragment.Origin().Class != agentharness.ContextOriginDerivedData {
			continue
		}
		for _, item := range payload.Items {
			if strings.Contains(item.Excerpt, "RETRIEVE-77") {
				recalled = true
			}
		}
	}
	if !recalled {
		joined, _ := json.Marshal(last.Messages)
		t.Fatalf("relevant compacted source was not recalled as typed derived data: %s", joined)
	}
	if ranker.count() == 0 {
		t.Fatal("semantic recall ranker was not used for the backward-looking request")
	}
}

func TestConversationAuxiliaryTaskProjectionPersistsSourcesAndSupersedes(t *testing.T) {
	repo := conversationRepository(t)
	type summaryMessage struct {
		Seq     int64  `json:"seq"`
		Content string `json:"content"`
	}
	type summaryInput struct {
		CurrentState []struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		} `json:"current_state"`
		NewMessages []summaryMessage `json:"new_messages"`
	}
	var mu sync.Mutex
	requests := []agentsdk.ConversationModelRequest{}
	model := conversationModelFunc(func(_ context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		mu.Lock()
		requests = append(requests, in)
		mu.Unlock()
		if in.Purpose != "summary" {
			return agentsdk.ConversationModelResult{Content: strings.Repeat("r", 280), Model: "state-fixture"}, nil
		}
		messages := conversationSemanticModelMessages(in.Messages)
		var input summaryInput
		if len(messages) != 2 || json.Unmarshal([]byte(messages[1].Content), &input) != nil {
			return agentsdk.ConversationModelResult{}, fmt.Errorf("invalid summary input")
		}
		updates := []map[string]any{}
		for _, message := range input.NewMessages {
			status := ""
			switch {
			case strings.Contains(message.Content, "REPORT_TASK_FIRST"):
				status = "In progress"
			case strings.Contains(message.Content, "REPORT_TASK_SECOND"):
				status = "Blocked by SEC-2"
			}
			if status != "" {
				updates = append(updates, map[string]any{"op": "upsert", "kind": "task", "subject": "OPS-10", "relation": "workflow", "value": "OPS-10 is " + status + " under Tobias.", "source_seqs": []int64{message.Seq}})
			}
		}
		retainIDs := make([]string, 0, len(input.CurrentState))
		for _, record := range input.CurrentState {
			if len(updates) > 0 && strings.Contains(record.Value, "OPS-10") {
				updates[0]["target_id"] = record.ID
				continue
			}
			retainIDs = append(retainIDs, record.ID)
		}
		raw, _ := json.Marshal(map[string]any{"handoff": "Continue the Granite reporting-service work.", "retain_ids": retainIDs, "updates": updates})
		return agentsdk.ConversationModelResult{Content: string(raw), Model: "state-fixture"}, nil
	})
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, conversationOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "state-projection"}, a)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 20; index++ {
		marker := "ordinary"
		if index == 0 {
			marker = "REPORT_TASK_FIRST"
		}
		if index == 10 {
			marker = "REPORT_TASK_SECOND"
		}
		run, sendErr := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: fmt.Sprintf("state-%d", index), Message: marker + " " + strings.Repeat("u", 330)}, a)
		if sendErr != nil {
			t.Fatal(sendErr)
		}
		if completed := waitConversation(t, service, conversation.ID, run.ID); completed.Status != "completed" {
			t.Fatalf("round %d failed: %+v", index, completed)
		}
	}
	summary, err := repo.Summary(t.Context(), conversation.ID, a)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Version != 4 || len(summary.Content.OpenItems) != 1 {
		t.Fatalf("state projection not persisted: %+v", summary)
	}
	record := strings.Split(summary.Content.OpenItems[0], "|")
	if len(record) != 5 || record[0] != "t" || !strings.HasPrefix(record[1], "key_") || !strings.Contains(record[2], "Blocked by SEC-2") || record[3] == "" || record[4] == "" {
		t.Fatalf("current state lost source or supersedes: %+v", record)
	}
	mu.Lock()
	defer mu.Unlock()
	last := requests[len(requests)-1]
	projected := false
	for _, message := range last.Messages {
		if message.Role != agentharness.ContextDataRole {
			continue
		}
		var payload struct {
			State []struct {
				Value        string `json:"value"`
				SupersedesID string `json:"supersedes_id"`
			} `json:"source_linked_state"`
		}
		fragment, ok := conversationContextPayload(message.Content, "conversation_summary", &payload)
		if !ok || fragment.Kind() != agentharness.ContextKindDerived || fragment.Trust() != agentharness.ContextTrustUntrustedData || fragment.Origin().Class != agentharness.ContextOriginDerivedData {
			continue
		}
		for _, item := range payload.State {
			if strings.Contains(item.Value, "Blocked by SEC-2") && item.SupersedesID != "" {
				projected = true
			}
		}
	}
	if !projected {
		joined, _ := json.Marshal(last.Messages)
		t.Fatalf("reply context did not assemble the typed current projection: %s", joined)
	}
}

func TestConversationInvalidSummaryIsRecoverableWithoutLosingMessages(t *testing.T) {
	repo := conversationRepository(t)
	var mu sync.Mutex
	bad := true
	model := conversationModelFunc(func(_ context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		if in.Purpose == "summary" {
			mu.Lock()
			fail := bad
			mu.Unlock()
			if fail {
				return agentsdk.ConversationModelResult{Content: "   "}, nil
			}
			return agentsdk.ConversationModelResult{Content: `{"handoff":"Continue with the retained conversation state.","retain_ids":[],"updates":[]}`}, nil
		}
		return agentsdk.ConversationModelResult{Content: strings.Repeat("r", 280)}, nil
	})
	s, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, conversationOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := conversationAuthority()
	c, err := s.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "bad-summary"}, a)
	if err != nil {
		t.Fatal(err)
	}
	var failed agentsdk.ConversationRun
	for i := 0; i < 12; i++ {
		r, err := s.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: fmt.Sprint("m", i), Message: strings.Repeat("u", 380)}, a)
		if err != nil {
			t.Fatal(err)
		}
		r = waitConversation(t, s, c.ID, r.ID)
		if r.Status == "failed" {
			failed = r
			break
		}
	}
	if failed.ID == "" || failed.ErrorCode != "context_failed" {
		t.Fatalf("expected compaction failure %+v", failed)
	}
	before, err := s.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{}, a)
	if err != nil || int64(len(before.Items)) != failed.UserSeq {
		t.Fatal("original messages missing")
	}
	mu.Lock()
	bad = false
	mu.Unlock()
	if _, err = s.Resume(t.Context(), c.ID, failed.ID, a); err != nil {
		t.Fatal(err)
	}
	if r := waitConversation(t, s, c.ID, failed.ID); r.Status != "completed" {
		t.Fatalf("resume %+v", r)
	}
	after, err := s.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{}, a)
	if err != nil || len(after.Items) != len(before.Items)+1 {
		t.Fatal("resume duplicated user message")
	}
}

func TestConversationModelRetryStopsAtConfiguredBound(t *testing.T) {
	repo := conversationRepository(t)
	var mu sync.Mutex
	calls := 0
	model := conversationStreamingModelFunc(func(context.Context, agentsdk.ConversationModelRequest, func(string) error) (agentsdk.ConversationModelResult, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return agentsdk.ConversationModelResult{}, &retryableExecutionError{details: agentsdk.ConversationModelFailureDetails{Retryable: true, ErrorCode: "provider_unavailable"}}
	})
	options := conversationOptions()
	options.MaxModelAttempts = 3
	options.ModelRetryBaseDelay = time.Millisecond
	options.ModelRetryMaxDelay = 2 * time.Millisecond
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	authority := conversationAuthority()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "bounded-retries"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "try within the bound"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, conversation.ID, run.ID)
	mu.Lock()
	actualCalls := calls
	mu.Unlock()
	if final.Status != "failed" || final.ErrorCode != "provider_unavailable" || actualCalls != 3 || len(final.ModelAttempts) != 3 || final.ModelAttempts[2].Status != "failed" || final.Metrics.ModelRetries != 2 {
		t.Fatalf("retry bound was not enforced: calls=%d run=%+v", actualCalls, final)
	}
}

func TestConversationWorkerRestartStartsNewAttemptWithFrozenSemanticInput(t *testing.T) {
	repo := conversationRepository(t)
	entered := make(chan agentsdk.ConversationModelRequest, 1)
	blocking := conversationStreamingModelFunc(func(ctx context.Context, r agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
		if err := emit("unfinished draft"); err != nil {
			return agentsdk.ConversationModelResult{}, err
		}
		entered <- r
		<-ctx.Done()
		return agentsdk.ConversationModelResult{}, ctx.Err()
	})
	s, err := conversationassembly.NewService(t.Context(), repo, blocking, conversationAuthority().RuntimeID, conversationOptions())
	if err != nil {
		t.Fatal(err)
	}
	a := conversationAuthority()
	c, err := s.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "restart", MemoryEnabled: true}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "m", Message: "remember"}, a)
	if err != nil {
		t.Fatal(err)
	}
	var before agentsdk.ConversationModelRequest
	select {
	case before = <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start")
	}
	s.Close()
	snapshot, err := repo.Run(t.Context(), c.ID, run.ID, a)
	if err != nil || snapshot.DraftText != "unfinished draft" {
		t.Fatal("shutdown lost committed draft", err)
	}
	if _, err = repo.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{ID: "changed", Title: "changed", Content: "new preference", Enabled: true}, a); err != nil {
		t.Fatal(err)
	}
	recovered := make(chan agentsdk.ConversationModelRequest, 1)
	model := conversationStreamingModelFunc(func(_ context.Context, r agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
		if r.Purpose == "memory" {
			return agentsdk.ConversationModelResult{Content: `{"candidates":[]}`}, nil
		}
		recovered <- r
		if err := emit("recovered output"); err != nil {
			return agentsdk.ConversationModelResult{}, err
		}
		return agentsdk.ConversationModelResult{Content: "recovered output"}, nil
	})
	second, err := conversationassembly.NewService(t.Context(), repo, model, a.RuntimeID, conversationOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	done := waitConversation(t, second, c.ID, run.ID)
	var after agentsdk.ConversationModelRequest
	select {
	case after = <-recovered:
	case <-time.After(3 * time.Second):
		t.Fatalf("recovered worker did not invoke the frozen Model adapter: run=%+v", done)
	}
	beforeMarker := strings.LastIndex(before.IdempotencyKey, ":run-attempt:")
	afterMarker := strings.LastIndex(after.IdempotencyKey, ":run-attempt:")
	if beforeMarker < 1 || afterMarker < 1 || before.IdempotencyKey == after.IdempotencyKey {
		t.Fatalf("restart did not assign distinct Model attempt identities: before=%q after=%q", before.IdempotencyKey, after.IdempotencyKey)
	}
	before.IdempotencyKey = before.IdempotencyKey[:beforeMarker]
	after.IdempotencyKey = after.IdempotencyKey[:afterMarker]
	if done.Status != "completed" || done.Attempt != 2 || done.DraftText != "" || !reflect.DeepEqual(before, after) {
		t.Fatalf("restart changed frozen semantic input: before=%+v after=%+v run=%+v", before, after, done)
	}
	if len(done.ModelAttempts) < 2 || done.ModelAttempts[0].RunAttempt != 1 || done.ModelAttempts[0].Status != "failed" || done.ModelAttempts[0].ErrorCode != "model_attempt_superseded" || done.ModelAttempts[1].RunAttempt != 2 || done.ModelAttempts[1].Status != "completed" {
		t.Fatalf("restart did not supersede the old Model Effect: %+v", done.ModelAttempts)
	}
}

func TestConversationModuleSaaSAndBrowserSurface(t *testing.T) {
	model := conversationModelFunc(func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		return agentsdk.ConversationModelResult{Content: "reply"}, nil
	})
	for _, mode := range []string{"module", "saas"} {
		t.Run(mode, func(t *testing.T) {
			a := conversationAuthority()
			var binding agentsdk.Binding
			var err error
			if mode == "module" {
				binding, err = newAgentModuleFactory(agentmodule.Options{ConversationProvider: model}).OpenModule(t.Context(), agentsdk.ApplicationRef{RuntimeID: a.RuntimeID}, newSQLiteModuleHost(t, a.RuntimeID))
			} else {
				svc, e := conversationassembly.NewService(t.Context(), conversationRepository(t), model, a.RuntimeID, conversationOptions())
				if e != nil {
					t.Fatal(e)
				}
				defer svc.Close()
				server, e := agentserver.New(agentserver.Config{APIKey: "secret", Conversations: svc, ConversationRuntimeID: a.RuntimeID})
				if e != nil {
					t.Fatal(e)
				}
				httpServer := httptest.NewServer(server.Handler())
				defer httpServer.Close()
				binding, err = agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: httpServer.URL, APIKey: "secret", Client: httpServer.Client()}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: a.RuntimeID}, saasRuntimeHost(a.RuntimeID))
				forged := httptest.NewRequest("POST", "/agent/v1/conversations/list", strings.NewReader(`{"authority":{"known":true,"runtime_id":"another","tenant_id":"tenant","user_id":"user"}}`))
				forged.Header.Set("Authorization", "Bearer secret")
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, forged)
				if response.Code != 403 {
					t.Fatalf("forged runtime status %d", response.Code)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			defer binding.Close(context.Background())
			svc := binding.(agentsdk.ConversationBinding).Conversations()
			// Host composition must retain the new adapter alongside business adapters.
			bindApplicationHost(t, binding, newTaskHost(binding.(agentpersistence.ExecutionStateBinding).AgentTaskState()))
			var adapter modulehttp.Adapter
			for _, candidate := range binding.(modulehttp.Provider).HTTPAdapters() {
				if candidate.Name() == "conversations" {
					adapter = candidate
				}
			}
			if adapter == nil {
				t.Fatal("conversation adapter disappeared after host binding")
			}
			call := func(method, path, body, user string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(method, path, strings.NewReader(body))
				if user != "" {
					request = request.WithContext(identitysdk.WithRequestIdentity(request.Context(), identitysdk.RequestIdentity{Principal: identitysdk.Principal{Known: true, TenantID: a.TenantID, UserID: user}}))
				}
				response := httptest.NewRecorder()
				adapter.Handler().ServeHTTP(response, request)
				return response
			}
			if r := call("GET", "/agent/conversations", "", ""); r.Code != 403 {
				t.Fatal("anonymous access allowed")
			}
			if r := call("POST", "/agent/conversations", `{"client_id":"forged","user_id":"another"}`, a.UserID); r.Code != 400 {
				t.Fatal("accepted caller identity")
			}
			created := call("POST", "/agent/conversations", `{"client_id":"browser"}`, a.UserID)
			var c agentsdk.Conversation
			if created.Code != 200 || json.Unmarshal(created.Body.Bytes(), &c) != nil {
				t.Fatalf("create %d %s", created.Code, created.Body)
			}
			sent := call("POST", "/agent/conversations/"+c.ID+"/messages", `{"client_message_id":"m","message":"hello"}`, a.UserID)
			var run agentsdk.ConversationRun
			if sent.Code != 202 || json.Unmarshal(sent.Body.Bytes(), &run) != nil {
				t.Fatalf("send %d %s", sent.Code, sent.Body)
			}
			if done := waitConversation(t, svc, c.ID, run.ID); done.Status != "completed" {
				t.Fatalf("run %+v", done)
			}
			trajectoryResponse := call("GET", "/agent/conversations/"+c.ID+"/runs/"+run.ID+"/trajectory", "", a.UserID)
			var trajectory agentsdk.ConversationTrajectory
			if trajectoryResponse.Code != 200 || json.Unmarshal(trajectoryResponse.Body.Bytes(), &trajectory) != nil || trajectory.SHA256 == "" || len(trajectory.Requests) != 1 || len(trajectory.Responses) != 1 {
				t.Fatalf("trajectory %d %s", trajectoryResponse.Code, trajectoryResponse.Body)
			}
			exported := call("GET", "/agent/conversations/"+c.ID+"/runs/"+run.ID+"/trajectory/export", "", a.UserID)
			if exported.Code != 200 || exported.Header().Get("Content-Type") != "application/json" || exported.Header().Get("X-Content-SHA256") == "" || !json.Valid(exported.Body.Bytes()) {
				t.Fatalf("trajectory export %d headers=%v body=%s", exported.Code, exported.Header(), exported.Body)
			}
			fixture := call("POST", "/agent/conversations/"+c.ID+"/runs/"+run.ID+"/trajectory/replay", `{"mode":"model_fixture"}`, a.UserID)
			var fixtureReplay agentsdk.ConversationTrajectoryReplay
			if fixture.Code != 200 || json.Unmarshal(fixture.Body.Bytes(), &fixtureReplay) != nil || fixtureReplay.EffectsExecuted || fixtureReplay.ConsumedRequests != 1 || len(fixtureReplay.RecordedResponses) != 1 {
				t.Fatalf("trajectory fixture %d %s", fixture.Code, fixture.Body)
			}
			comparison := call("POST", "/agent/conversations/"+c.ID+"/runs/"+run.ID+"/trajectory/compare", `{"other":{"conversation_id":"`+c.ID+`","run_id":"`+run.ID+`"}}`, a.UserID)
			var compared agentsdk.ConversationTrajectoryComparison
			if comparison.Code != 200 || json.Unmarshal(comparison.Body.Bytes(), &compared) != nil || !compared.Equal || len(compared.Differences) != 0 {
				t.Fatalf("trajectory comparison %d %s", comparison.Code, comparison.Body)
			}
			forked := call("POST", "/agent/conversations/"+c.ID+"/runs/"+run.ID+"/forks", `{"client_id":"browser-fork","title":"Alternative"}`, a.UserID)
			var fork agentsdk.Conversation
			if forked.Code != 200 || json.Unmarshal(forked.Body.Bytes(), &fork) != nil || fork.Fork == nil || fork.Fork.ConversationID != c.ID || fork.ActiveRunID != "" {
				t.Fatalf("conversation fork %d %s", forked.Code, forked.Body)
			}
			replay := call("POST", "/agent/conversations/"+c.ID+"/messages", `{"client_message_id":"m","message":"hello"}`, a.UserID)
			var repeated agentsdk.ConversationRun
			_ = json.Unmarshal(replay.Body.Bytes(), &repeated)
			if repeated.ID != run.ID {
				t.Fatal("HTTP replay duplicated run")
			}
			if r := call("GET", "/agent/conversations/"+c.ID, "", "another"); r.Code != 404 {
				t.Fatalf("foreign read %d %s", r.Code, r.Body)
			}
			events := call("GET", "/agent/conversations/"+c.ID+"/runs/"+run.ID+"/events/stream?after_seq=1", "", a.UserID)
			if events.Code != 200 || !strings.Contains(events.Body.String(), "event: run.completed") || strings.Contains(events.Body.String(), "id: 1\n") {
				t.Fatalf("SSE replay %d %s", events.Code, events.Body)
			}
			if r := call("GET", "/agent/conversations?limit=invalid", "", a.UserID); r.Code != 400 {
				t.Fatal("invalid pagination accepted")
			}
		})
	}
}

func TestConversationPersistsSafeProviderFailureCategories(t *testing.T) {
	for _, tc := range []struct{ code, want string }{{"agent.conversation.provider_quota_exhausted", "provider_quota_exhausted"}, {"agent.conversation.provider_rate_limited", "provider_rate_limited"}, {"agent.conversation.provider_timeout", "provider_timeout"}, {"private-untrusted-error", "provider_failed"}} {
		t.Run(tc.want, func(t *testing.T) {
			model := conversationModelFunc(func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
				return agentsdk.ConversationModelResult{}, &agentsdk.Error{Class: "unavailable", Code: tc.code, Message: "private provider detail"}
			})
			service, err := conversationassembly.NewService(t.Context(), conversationRepository(t), model, conversationAuthority().RuntimeID, conversationOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "provider-failure"}, conversationAuthority())
			if err != nil {
				t.Fatal(err)
			}
			run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "message", Message: "hello"}, conversationAuthority())
			if err != nil {
				t.Fatal(err)
			}
			result := waitConversation(t, service, c.ID, run.ID)
			if result.Status != "failed" || result.ErrorCode != tc.want {
				t.Fatalf("unexpected persisted failure: %+v", result)
			}
		})
	}
}
