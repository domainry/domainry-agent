package agentevalpostgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	modeladapter "github.com/domainry/domainry-agent/internal/adapters/model"
	"github.com/domainry/domainry-agent/internal/agenteval"
	coreadapters "github.com/domainry/domainry-agent/internal/agentevalsqlite"
	"github.com/domainry/domainry-agent/internal/testsupport/databasetest"
)

type isolationAdapter struct {
	mu          sync.Mutex
	schemas     []string
	seedCounter int
	driftSeed   bool
}

func (adapter *isolationAdapter) Seed(ctx context.Context, environment *coreadapters.Environment, request coreadapters.SeedRequest) (*coreadapters.SeedSnapshot, error) {
	if _, err := environment.Database.ExecContext(ctx, "INSERT INTO _schema_migrations (owner, name, checksum, applied_at, version, dirty) VALUES ('evaluation-seed', 'frozen', 'frozen', 1, 1000000, false)"); err != nil {
		return nil, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	adapter.seedCounter++
	seed := "frozen"
	if adapter.driftSeed {
		seed = fmt.Sprintf("seed-%d", adapter.seedCounter)
	}
	return coreadapters.NewSeedSnapshot(map[string]string{"runtime_seed": "frozen"}, map[string]any{"case": request.Case, "seed": seed})
}

func (adapter *isolationAdapter) Run(ctx context.Context, environment *coreadapters.Environment, _ agenteval.RunRequest, _ json.RawMessage) (agenteval.DriverResult, error) {
	var count int
	if err := environment.Database.QueryRowContext(ctx, "SELECT COUNT(*) FROM _schema_migrations WHERE owner = 'evaluation-seed'").Scan(&count); err != nil {
		return agenteval.DriverResult{}, err
	}
	if count != 1 || !strings.HasPrefix(environment.DatabaseSchema, "domainry_eval_") || environment.DatabasePath != "" {
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation schema is not isolated")
	}
	adapter.mu.Lock()
	adapter.schemas = append(adapter.schemas, environment.DatabaseSchema)
	adapter.mu.Unlock()
	return agenteval.DriverResult{}, nil
}

func TestDriverReusesOnePostgreSQLSchemaWithSetBasedResetAndCleansItOnce(t *testing.T) {
	postgres := databasetest.OpenPostgreSQL(t)
	adapter := &isolationAdapter{}
	driver, err := New(t.TempDir(), postgres.DSN(), map[string]coreadapters.Adapter{"isolation": adapter}, coreadapters.NewSimulatedEvaluationModelSource())
	if err != nil {
		t.Fatal(err)
	}
	request := postgresDriverRequest()
	if _, err = driver.Run(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	request.Arm = agenteval.ArmPlan{Arm: agenteval.ArmDomainry, ConfigVersion: "domainry-v1"}
	if _, err = driver.Run(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if len(adapter.schemas) != 2 || adapter.schemas[0] != adapter.schemas[1] {
		t.Fatalf("schemas=%v", adapter.schemas)
	}
	if err = driver.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err = postgres.Database().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM pg_namespace WHERE nspname = $1", adapter.schemas[0]).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("PostgreSQL evaluation left %d schemas behind: %v", remaining, adapter.schemas)
	}
}

func TestCoreDriverReusesOneSchemaAcrossFullDevelopmentSuite(t *testing.T) {
	postgres := databasetest.OpenPostgreSQL(t)
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "pg-core-runtime", TenantID: "pg-core-tenant", UserID: "pg-core-user"}
	driver, err := NewCoreDriver(t.TempDir(), postgres.DSN(), authority, coreadapters.NewSimulatedEvaluationModelSource())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "postgres-core-corpus-test", BaselineConfigVersion: "baseline-v01", DomainryConfigVersion: "domainry-v01",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	if report.CaseCount != len(agenteval.CoreCategories) || report.Arms[agenteval.ArmDomainry].SuccessfulCases != len(agenteval.CoreCategories) {
		t.Fatalf("report=%+v", report)
	}
	var remaining int
	schema := "domainry_eval_" + driver.nonce
	if err = postgres.Database().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM pg_namespace WHERE nspname = $1", schema).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("PostgreSQL evaluation left reusable schema %s behind", schema)
	}
}

func TestDriverRejectsSeedDriftBetweenArms(t *testing.T) {
	postgres := databasetest.OpenPostgreSQL(t)
	adapter := &isolationAdapter{driftSeed: true}
	driver, err := New(t.TempDir(), postgres.DSN(), map[string]coreadapters.Adapter{"isolation": adapter}, coreadapters.NewSimulatedEvaluationModelSource())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := driver.Close(context.Background()); closeErr != nil {
			t.Errorf("close PostgreSQL evaluation Driver: %v", closeErr)
		}
	})
	request := postgresDriverRequest()
	if _, err = driver.Run(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	request.Arm = agenteval.ArmPlan{Arm: agenteval.ArmDomainry, ConfigVersion: "domainry-v1"}
	if _, err = driver.Run(t.Context(), request); err == nil || !strings.Contains(err.Error(), "seed drifted between arms") {
		t.Fatalf("seed drift was accepted: %v", err)
	}
}

func TestDriverExecutesProductionHTTPModelAndCollectsExternalEvidence(t *testing.T) {
	postgres := databasetest.OpenPostgreSQL(t)
	var requests atomic.Int32
	var streamingRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Header.Get("Idempotency-Key") == "" {
			t.Error("production model request has no idempotency key")
		}
		var payload struct {
			Stream          bool   `json:"stream"`
			ReasoningEffort string `json:"reasoning_effort"`
			MaxTokens       int    `json:"max_tokens"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode production model request: %v", err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if !payload.Stream {
			writer.Header().Set("Content-Type", "application/json")
			fmt.Fprint(writer, `{"model":"served","choices":[{"index":0,"message":{"role":"assistant","content":"requirement change source recorded"},"finish_reason":"stop"}],"usage":{"prompt_tokens":24,"completion_tokens":4,"cost_micros":10}}`)
			return
		}
		if payload.ReasoningEffort != "low" || payload.MaxTokens != 1024 {
			t.Errorf("unexpected frozen no-Tool budget: effort=%q max_tokens=%d", payload.ReasoningEffort, payload.MaxTokens)
		}
		streamingRequests.Add(1)
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"model\":\"served\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"requirement change source recorded\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(writer, "data: {\"model\":\"served\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(writer, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":24,\"completion_tokens\":4,\"cost_micros\":10}}\n\n")
		fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()
	config := modeladapter.ConversationModelConfig{
		Provider: modeladapter.ConversationProviderCompatible, Protocol: modeladapter.ConversationProtocolChat,
		URL: server.URL, Model: "http-evaluation-model", MaxOutputTokens: 8192, ContextTokenLimit: 128_000, Client: server.Client(),
		ReasoningEfforts: []string{"high", "low"}, DefaultReasoningEffort: "high", NoToolReasoningEffort: "low", NoToolMaxOutputTokens: 1024,
	}
	probe, err := modeladapter.NewConversationModel(config)
	if err != nil {
		t.Fatal(err)
	}
	identity := probe.ConversationModelIdentity()
	modelSpec := agenteval.Model{Provider: identity.Provider, Protocol: identity.Protocol, Model: identity.Model, Fingerprint: identity.Fingerprint, ReasoningEffort: "high"}
	source, err := coreadapters.NewExternalEvaluationModelSource(coreadapters.ExternalModelFactoryFunc(func(context.Context, agenteval.RunRequest) (agentsdk.ConversationModel, error) {
		model, modelErr := modeladapter.NewConversationModel(config)
		if modelErr != nil {
			return nil, modelErr
		}
		return model, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "pg-live-runtime", TenantID: "pg-live-tenant", UserID: "pg-live-user"}
	adapter, err := coreadapters.NewRequirementChangeAdapter(authority)
	if err != nil {
		t.Fatal(err)
	}
	driver, err := New(t.TempDir(), postgres.DSN(), map[string]coreadapters.Adapter{"requirement_change": adapter}, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := driver.Close(context.Background()); closeErr != nil {
			t.Errorf("close PostgreSQL evaluation Driver: %v", closeErr)
		}
	})
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "test-commit", BaselineConfigVersion: "baseline-v1", DomainryConfigVersion: "domainry-v1", Model: modelSpec,
		Budget: agenteval.Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	var scenario agenteval.Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "requirement_change" {
			scenario = candidate
			break
		}
	}
	baseline, err := driver.Run(t.Context(), agenteval.RunRequest{SuiteID: plan.ID, Split: plan.Split, Arm: plan.Arms[0], Case: scenario})
	if err != nil {
		t.Fatal(err)
	}
	domainry, err := driver.Run(t.Context(), agenteval.RunRequest{SuiteID: plan.ID, Split: plan.Split, Arm: plan.Arms[1], Case: scenario})
	if err != nil {
		t.Fatal(err)
	}
	providerCalls := []*agenteval.ExternalProviderCallBatch{baseline.ProviderCallBatch, domainry.ProviderCallBatch}
	if requests.Load() != 2 {
		t.Fatalf("HTTP requests=%d want=2", requests.Load())
	}
	if streamingRequests.Load() != 2 {
		t.Fatalf("streaming HTTP requests=%d want=2", streamingRequests.Load())
	}
	for _, batch := range providerCalls {
		if batch == nil || batch.Scope.Workload != agenteval.ProviderWorkloadExecution || len(batch.Calls) != 1 || !batch.Calls[0].Succeeded || batch.Calls[0].InputTokens != 24 || batch.Calls[0].OutputTokens != 4 || batch.Calls[0].FirstTokenMicros < 1 || batch.Calls[0].ReasoningEffort != "low" || batch.Calls[0].MaxOutputTokens != 1024 || batch.Calls[0].RequireToolCall || batch.Calls[0].ToolCount != 0 {
			t.Fatalf("external Provider batch=%+v", batch)
		}
	}
}

func postgresDriverRequest() agenteval.RunRequest {
	return agenteval.RunRequest{
		SuiteID: "postgres-suite", Split: "development", Arm: agenteval.ArmPlan{Arm: agenteval.ArmBaseline, ConfigVersion: "baseline-v1"},
		Case: agenteval.Scenario{ID: "case", Category: "isolation", Input: json.RawMessage(`{"seed":"frozen"}`)},
	}
}

var _ coreadapters.Adapter = (*isolationAdapter)(nil)
