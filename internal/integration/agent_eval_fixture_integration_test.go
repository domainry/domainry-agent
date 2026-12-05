package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/artifactkernel"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	_ "modernc.org/sqlite"
)

type agentEvalFixtureModel struct {
	integrationTokenEstimator
	mu    sync.Mutex
	calls int
}

func (*agentEvalFixtureModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected text-only model call")
}

func (*agentEvalFixtureModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "fixture-model", Fingerprint: "fixture-model-v1"}
}

func (*agentEvalFixtureModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{"high"}}
}

func (*agentEvalFixtureModel) ConversationModelDefaultReasoningEffort() string { return "high" }
func (*agentEvalFixtureModel) ConversationModelMaxOutputTokens() int           { return 4096 }

func (*agentEvalFixtureModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *agentEvalFixtureModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.calls++
	number := model.calls
	model.mu.Unlock()
	switch number {
	case 1:
		return agentsdk.ConversationStepResult{
			Message:      agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "fixture-call", Name: "lookup_record", Arguments: `{"key":"alpha"}`}}},
			FinishReason: "tool_calls", Model: "fixture-model", Usage: map[string]any{"input_tokens": 20, "output_tokens": 4, "cost_micros": 100},
		}, nil
	case 2:
		if len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Role != "tool" || request.Messages[len(request.Messages)-1].ToolCallID != "fixture-call" {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("recorded tool result is missing")
		}
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "record alpha is active"}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
		return agentsdk.ConversationStepResult{
			Message:      agentsdk.ConversationStepMessage{Role: "assistant", Content: "record alpha is active"},
			FinishReason: "stop", Model: "fixture-model", Usage: map[string]any{"input_tokens": 30, "output_tokens": 5, "cost_micros": 200},
		}, nil
	default:
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected model call %d", number)
	}
}

type agentEvalFixtureToolHost struct {
	mu      sync.Mutex
	invokes int
}

func agentEvalToolDefinition() agentsdk.ConversationToolDefinition {
	return agentsdk.ConversationToolDefinition{
		Key: "lookup_record", Version: "1", Description: "Look up an isolated test record", ActionKey: "records.read", Effect: "read", Idempotency: "key",
		InputSchema:    json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"],"additionalProperties":false}`),
		OutputSchema:   json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"},"status":{"type":"string"}},"required":["key","status"],"additionalProperties":false}`),
		MaxOutputBytes: 1024, TimeoutMillis: 1000,
	}
}

func (*agentEvalFixtureToolHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{agentEvalToolDefinition()}, nil
}

func (*agentEvalFixtureToolHost) AuthorizeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: request.Authority == conversationAuthority(), Revision: "fixture-authorization-v1"}, nil
}

func (host *agentEvalFixtureToolHost) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.mu.Lock()
	host.invokes++
	host.mu.Unlock()
	if request.Call.ID != "fixture-call" {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected tool call %q", request.Call.ID)
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"key":"alpha","status":"active"}`), ResourceID: "alpha"}, nil
}

func (*agentEvalFixtureToolHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected reconciliation")
}

func (host *agentEvalFixtureToolHost) invokeCount() int {
	host.mu.Lock()
	defer host.mu.Unlock()
	return host.invokes
}

func TestAgentEvalFullFixtureReplaysRealConversationWithoutLiveEffects(t *testing.T) {
	temporary := t.TempDir()
	seedPath := filepath.Join(temporary, "seed.db")
	recordPath := filepath.Join(temporary, "record.db")
	replayPath := filepath.Join(temporary, "replay.db")
	authority := conversationAuthority()

	seedRepository, seedDatabase, closeSeed := openAgentEvalRepository(t, seedPath, true)
	conversation, err := seedRepository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "agent-eval-fixture", Title: "Fixture replay"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	seedService := newAgentEvalConversationServiceWithoutExecutionRuntime(t, seedRepository, &agentEvalFixtureModel{}, &agentEvalFixtureToolHost{})
	run, err := seedService.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "agent-eval-message", Message: "Look up record alpha"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	seedService.Close()
	if _, err = seedDatabase.ExecContext(t.Context(), "PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatal(err)
	}
	closeSeed()
	copyAgentEvalDatabase(t, seedPath, recordPath)
	copyAgentEvalDatabase(t, seedPath, replayPath)

	baseModel := &agentEvalFixtureModel{}
	injector, err := agenteval.NewFailureInjector([]agenteval.FailureSpec{{
		ID: "transient-model-step", Stage: agenteval.FailureStageModelStep, Occurrence: 1, ErrorCode: "provider_busy", Retryable: true, RetryAfterMilliseconds: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	injectedModel, err := agenteval.NewFailureInjectingModel(baseModel, injector)
	if err != nil {
		t.Fatal(err)
	}
	recordingModel, err := agenteval.NewRecordingModel(injectedModel)
	if err != nil {
		t.Fatal(err)
	}
	baseTools := &agentEvalFixtureToolHost{}
	recordingTools, err := agenteval.NewRecordingToolHost(baseTools)
	if err != nil {
		t.Fatal(err)
	}
	recordRepository, _, closeRecordRepository := openAgentEvalRepository(t, recordPath, false)
	recordService := newAgentEvalConversationService(t, recordRepository, recordingModel, recordingTools)
	recordedRun := waitConversation(t, recordService, conversation.ID, run.ID)
	if recordedRun.Status != "completed" || recordedRun.Metrics.ModelCalls != 3 || recordedRun.Metrics.ModelRetries != 1 || recordedRun.Metrics.ToolCalls != 1 {
		t.Fatalf("recorded run=%+v", recordedRun)
	}
	if err = injector.AssertInjected(); err != nil {
		t.Fatal(err)
	}
	recordedTrajectory, err := recordService.ConversationTrajectory(t.Context(), conversation.ID, run.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	recordService.Close()
	closeRecordRepository()
	modelFixture, err := recordingModel.Fixture("real-conversation-model-v1")
	if err != nil {
		t.Fatal(err)
	}
	toolFixture, err := recordingTools.Fixture("real-conversation-tools-v1")
	if err != nil {
		t.Fatal(err)
	}
	if baseTools.invokeCount() != 1 {
		t.Fatalf("recording invoked the isolated tool %d times", baseTools.invokeCount())
	}

	replayModel, err := agenteval.NewReplayModel(modelFixture)
	if err != nil {
		t.Fatal(err)
	}
	replayTools, err := agenteval.NewReplayToolHost(toolFixture)
	if err != nil {
		t.Fatal(err)
	}
	replayRepository, _, closeReplayRepository := openAgentEvalRepository(t, replayPath, false)
	replayService := newAgentEvalConversationService(t, replayRepository, replayModel, replayTools)
	replayedRun := waitConversation(t, replayService, conversation.ID, run.ID)
	if replayedRun.Status != "completed" || replayedRun.Metrics.ModelCalls != 3 || replayedRun.Metrics.ModelRetries != 1 || replayedRun.Metrics.ToolCalls != 1 {
		t.Fatalf("replayed run=%+v", replayedRun)
	}
	replayedTrajectory, err := replayService.ConversationTrajectory(t.Context(), conversation.ID, run.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	replayService.Close()
	closeReplayRepository()

	evidence, usage, err := agenteval.FullFixtureObservation(replayedTrajectory, modelFixture, replayModel, &toolFixture, replayTools)
	if err != nil {
		t.Fatal(err)
	}
	if len(recordedTrajectory.Requests) != 2 || len(replayedTrajectory.Requests) != 2 || evidence.ExpectedModelCalls != 3 || evidence.ConsumedModelCalls != 3 || evidence.ExpectedToolCalls != 1 || evidence.ConsumedToolCalls != 1 || evidence.ExpectedToolInteractions != len(toolFixture.Calls) || evidence.ExternalProviderCalls != 0 || evidence.LocalModelCalls != 0 || evidence.LiveToolExecutions != 0 || evidence.LiveToolInteractions != 0 || evidence.RejectedToolCalls != 0 {
		t.Fatalf("evidence=%+v recorded=%+v replayed=%+v", evidence, recordedTrajectory, replayedTrajectory)
	}
	if usage.ModelCalls != 3 || usage.ToolCalls != 1 || usage.InputTokens != 50 || usage.OutputTokens != 9 || usage.CostMicros != 300 {
		t.Fatalf("usage=%+v", usage)
	}
	if baseTools.invokeCount() != 1 {
		t.Fatalf("replay repeated the isolated business effect: invokes=%d", baseTools.invokeCount())
	}
}

func newAgentEvalConversationService(t *testing.T, repository *agentstore.ConversationStore, model agentsdk.ConversationModel, tools agentsdk.ConversationToolHost) *agentapplication.ConversationService {
	t.Helper()
	service, err := conversationassembly.NewService(t.Context(), repository, model, conversationAuthority().RuntimeID, agentEvalConversationOptions(tools))
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func newAgentEvalConversationServiceWithoutExecutionRuntime(t *testing.T, repository *agentstore.ConversationStore, model agentsdk.ConversationModel, tools agentsdk.ConversationToolHost) *agentapplication.ConversationService {
	t.Helper()
	service, err := conversationassembly.NewServiceWithoutExecutionRuntime(t.Context(), repository, model, conversationAuthority().RuntimeID, agentEvalConversationOptions(tools))
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func agentEvalConversationOptions(tools agentsdk.ConversationToolHost) agentapplication.ConversationOptions {
	options := conversationOptions()
	options.ToolHost = tools
	options.ToolDefinitions = []agentsdk.ConversationToolDefinition{agentEvalToolDefinition()}
	options.SourceAuthorizationBatcher = allowSourceAuthorizationBatch{}
	options.RunPlanningEnabled = false
	// This fixture verifies record/replay determinism, not lease takeover. Its
	// copied SQLite database has one connection, so a 300ms lease can expire
	// behind an ordinary fsync and prevent the heartbeat from acquiring that
	// connection. Production lease/fence behavior is covered by the PostgreSQL
	// acceptance suite; keep this local-driver fixture outside that timing race.
	options.Lease = 30 * time.Second
	options.RunTimeout = 30 * time.Second
	options.ModelRetryBaseDelay = time.Millisecond
	options.ModelRetryMaxDelay = 5 * time.Millisecond
	return options
}

func openAgentEvalRepository(t *testing.T, databasePath string, initialize bool) (*agentstore.ConversationStore, *sql.DB, func()) {
	t.Helper()
	database, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	renderer, err := agentinfra.Renderer("sqlite", "")
	if err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if initialize {
		if err = agentinfra.EnsureSchema(t.Context(), database, "sqlite", ""); err != nil {
			_ = database.Close()
			t.Fatal(err)
		}
		migration, migrationErr := sharedartifact.SchemaMigrationForDialect(renderer)
		if migrationErr != nil {
			_ = database.Close()
			t.Fatal(migrationErr)
		}
		for _, statement := range migration.Statements {
			if _, err = database.ExecContext(t.Context(), statement); err != nil {
				_ = database.Close()
				t.Fatal(err)
			}
		}
	}
	store, err := agentinfra.NewAgentStore(database, renderer, "sqlite", "agent-eval-fixture")
	if err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	content, err := artifactkernel.NewContentFiles(databasePath + ".artifacts")
	if err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err = store.BindArtifactPersistence(sharedartifact.NewSQLStore(database, renderer), content, content); err != nil {
		_ = content.Close()
		_ = database.Close()
		t.Fatal(err)
	}
	var once sync.Once
	closeRepository := func() {
		once.Do(func() {
			_ = content.Close()
			_ = database.Close()
		})
	}
	return assembleConversationRepository(t, store), database, closeRepository
}

func copyAgentEvalDatabase(t *testing.T, source, target string) {
	t.Helper()
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(target, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
