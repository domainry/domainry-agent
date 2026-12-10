package moduleassembly

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/contracttest"
	agentlifecycle "github.com/domainry/domainry-agent-sdk/lifecycle"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	provider "github.com/domainry/domainry-agent/internal/adapters/model"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/artifactkernel"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	shareddefinition "github.com/domainry/domainry-foundation/definition"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
	sharedsubjectlifecycle "github.com/domainry/domainry-foundation/subjectlifecycle"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
	ormdialect "github.com/domainry/domainry-orm/dialect"
	_ "modernc.org/sqlite"
	"testing"
)

type host struct {
	runtimeID      string
	database       *sql.DB
	dialect        modulehost.Dialect
	applied        []modulehost.SchemaMigration
	owners         []string
	appliedByOwner map[string]bool
	content        *artifactkernel.ContentFiles
}

type allowConversationExecution struct{}

func (allowConversationExecution) AuthorizeConversationExecution(context.Context, agentsdk.ConversationExecutionAuthorizationRequest) (agentsdk.ConversationExecutionAuthorization, error) {
	return agentsdk.ConversationExecutionAuthorization{Granted: true, Revision: "factory-test-v1"}, nil
}

func testFactory(options Options) *Factory {
	return NewFactory(options)
}

func TestRunExecutionRecoveryIntervalPreventsDatabaseHotPolling(t *testing.T) {
	for _, test := range []struct {
		configured time.Duration
		want       time.Duration
	}{
		{want: 500 * time.Millisecond},
		{configured: 5 * time.Millisecond, want: 100 * time.Millisecond},
		{configured: time.Second, want: time.Second},
	} {
		if got := runExecutionRecoveryInterval(test.configured); got != test.want {
			t.Fatalf("recovery interval for %s = %s, want %s", test.configured, got, test.want)
		}
	}
}

func TestModuleMigrationCreatesUnifiedAgentTablesAndIndexes(t *testing.T) {
	host := newHost(t, "unified-runs")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"run_id":"provider","status":"accepted"}}`))
	}))
	defer upstream.Close()
	if _, err := testFactory(Options{BaseURL: upstream.URL, APIKey: "key", AgentID: 1, Client: upstream.Client()}).OpenModule(t.Context(), agentsdk.ApplicationRef{RuntimeID: "unified-runs"}, host); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_agent_runs'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unified run table=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name LIKE 'idx_agent_run_%'`).Scan(&count); err != nil || count != 24 {
		t.Fatalf("unified run indexes=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pragma_table_info('_agent_runs') WHERE name IN ('harness_mode','harness_envelope_digest','harness_input_contract','harness_input_version','harness_input_digest','harness_spec_digest','harness_policy_revision','harness_policy_digest','harness_relation_kind','harness_parent_run_id','harness_parent_effect_id','harness_max_delegated_cost_units','harness_delegated_cost_units','harness_child_admission_revision','harness_admitted_child_count','harness_delegated_cost_reserved')`).Scan(&count); err != nil || count != 16 {
		t.Fatalf("Harness physical identity columns=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('_agent_task_runs','_agent_interactive_runs','_agent_conversation_runs')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("retired run tables=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_agent_run_steps'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unified run-step table=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('_agent_conversation_steps','_agent_conversation_tool_calls','_agent_conversation_step_sources')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("retired run-step tables=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_agent_tasks'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unified task table=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('_agent_conversation_tasks','_agent_conversation_task_plans','_agent_conversation_follow_up_states','_agent_conversation_follow_up_events')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("retired task tables=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_agent_peer_links'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unified peer-link table=%d err=%v", count, err)
	}
	if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('_agent_peer_instances','_agent_delegations','_agent_delegation_agreements','_agent_delegation_assignments','_agent_delegation_deliveries','_agent_delegation_disagreements','_agent_delegation_participants','_agent_peer_use_grants')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("retired peer tables=%d err=%v", count, err)
	}
}

func newHost(t *testing.T, runtimeID string) *host {
	t.Helper()
	database, err := sql.Open("sqlite", "file:agent-module-"+runtimeID+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	dialect, err := ormdialect.New(ormdialect.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	renderer := dialect.WithSchema("")
	content, err := artifactkernel.NewContentFiles(filepath.Join(t.TempDir(), "shared-artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = content.Close() })
	return &host{runtimeID: runtimeID, database: database, dialect: renderer, content: content}
}

func (h *host) RuntimeID() string                                   { return h.runtimeID }
func (h *host) Database() modulehost.Database                       { return h.database }
func (h *host) Dialect() modulehost.Dialect                         { return h.dialect }
func (h *host) Migrations() modulehost.MigrationRegistrar           { return h }
func (h *host) ArtifactContentStore() sharedartifact.ContentStore   { return h.content }
func (h *host) ArtifactContentWriter() sharedartifact.ContentWriter { return h.content }
func (*host) Driver() string                                        { return "sqlite" }
func (*host) Schema() string                                        { return "" }
func (h *host) ApplyOwnedMigrations(ctx context.Context, owner string, migrations []modulehost.SchemaMigration) error {
	if owner != "agent" && owner != sharedartifact.MigrationOwner && owner != shareddefinition.MigrationOwner && owner != sharedoperation.MigrationOwner && owner != sharedsubjectlifecycle.MigrationOwner && owner != sharedworkerscope.MigrationOwner {
		return &agentsdk.Error{Code: "wrong_owner", Message: owner}
	}
	h.owners = append(h.owners, owner)
	if h.appliedByOwner == nil {
		h.appliedByOwner = map[string]bool{}
	}
	for _, migration := range migrations {
		key := fmt.Sprintf("%s/%d", owner, migration.Version)
		if h.appliedByOwner[key] {
			continue
		}
		for _, statement := range migration.Statements {
			if _, err := h.database.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		h.appliedByOwner[key] = true
		if owner == "agent" {
			h.applied = append(h.applied, migration)
		}
	}
	return nil
}

func TestModuleDescriptor(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"run_id":"provider-1","status":"accepted"}}`))
	}))
	defer upstream.Close()
	host := newHost(t, "runtime")
	b, err := testFactory(Options{BaseURL: upstream.URL, APIKey: "key", AgentID: 1, Client: upstream.Client()}).OpenModule(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, host)
	if err != nil {
		t.Fatal(err)
	}
	if b.Descriptor().Mode != agentsdk.DeploymentModeModule {
		t.Fatalf("descriptor=%+v", b.Descriptor())
	}
	if len(host.applied) != 17 {
		t.Fatalf("Agent migrations=%d", len(host.applied))
	}
	for _, owner := range []string{sharedoperation.MigrationOwner, sharedworkerscope.MigrationOwner, sharedsubjectlifecycle.MigrationOwner, agentstore.MigrationOwner} {
		if !slices.Contains(host.owners, owner) {
			t.Fatalf("module migration owner %q missing from %v", owner, host.owners)
		}
	}
	for _, table := range []string{sharedoperation.TableName, sharedworkerscope.TableName, "_subject_requests", "_subject_steps"} {
		var count int
		if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("module-owned table %s count=%d err=%v", table, count, err)
		}
	}
	for _, retired := range []string{"_agent_document_parses", "_agent_owner_operation_receipts", "_agent_collaboration_mutations"} {
		var count int
		if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, retired).Scan(&count); err != nil || count != 0 {
			t.Fatalf("retired Agent table %s count=%d err=%v", retired, count, err)
		}
	}
	for _, table := range []string{shareddefinition.TableName, shareddefinition.VersionTableName} {
		var count int
		if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("shared Definition table %s count=%d err=%v", table, count, err)
		}
	}
	for _, table := range []string{"_agent_skill_definitions", "_agent_definitions", "_agent_task_definitions", "_agent_entrypoint_definitions", "_agent_service_principal_definitions"} {
		var count int
		if err := host.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("private Agent Definition table %s count=%d err=%v", table, count, err)
		}
	}
	if latest := host.applied[len(host.applied)-1]; latest.Version != 38 || latest.Name != "agent_context_lineage" {
		t.Fatalf("Agent latest owned migration=%+v", latest)
	}
	contracttest.VerifyBinding(t, b, agentsdk.DeploymentModeModule)
	subjects, ok := b.(agentlifecycle.SubjectBinding)
	if !ok {
		t.Fatal("Agent module omitted subject lifecycle binding")
	}
	owners := []string{}
	for _, handler := range subjects.LifecycleSubjectHandlers() {
		owners = append(owners, handler.Owner(t.Context()))
	}
	if strings.Join(owners, ",") != "agent" {
		t.Fatalf("subject lifecycle owners=%v", owners)
	}
	ctx := agentsdk.WithAuthorizedServiceAction(t.Context(), agentsdk.ActionAgentTaskExecutionStart, agentsdk.AgentRuntimeServiceAudience)
	result, err := b.TaskRunner().Start(ctx, agentsdk.TaskRequest{TaskRunID: "task", TenantID: "tenant", IdempotencyKey: "operation-key", Deadline: time.Now().Add(time.Minute), Input: map[string]any{}, Task: agentsdk.AgentTaskDefinition{ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "review", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"}, SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true}})
	if err != nil || result.ExternalRunID != "tenant/task" || result.Status != agentsdk.ProviderRunAccepted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestModuleCanPublishDefinitionsBeforeProviderConfiguration(t *testing.T) {
	host := newHost(t, "runtime-unconfigured")
	binding, err := testFactory(Options{}).OpenModule(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime-unconfigured"}, host)
	if err != nil {
		t.Fatalf("open unconfigured Agent module: %v", err)
	}
	t.Cleanup(func() { _ = binding.Close(t.Context()) })
	if _, err := binding.InteractiveRunner().Run(t.Context(), agentsdk.InteractiveRequest{}); err == nil || !strings.Contains(err.Error(), "provider is not configured") {
		t.Fatalf("unconfigured provider invocation error=%v", err)
	}
}

func TestModuleReleaseConfigurationRequiresBuildProvenance(t *testing.T) {
	_, err := registerConfiguredReleaseManifest(t.Context(), nil, "release-manifest.json", "source-manifest.json", "", "evidence-index.json", "gate-report.json", "")
	if err == nil || !strings.Contains(err.Error(), "AGENT_RELEASE_BUILD_PROVENANCE_FILE") {
		t.Fatalf("module release configuration without Build Provenance was accepted: %v", err)
	}
}

func TestModuleReleaseConfigurationRequiresEvidenceIndex(t *testing.T) {
	_, err := registerConfiguredReleaseManifest(t.Context(), nil, "release-manifest.json", "source-manifest.json", "build-provenance.json", "", "gate-report.json", "")
	if err == nil || !strings.Contains(err.Error(), "AGENT_RELEASE_EVIDENCE_INDEX_FILE") {
		t.Fatalf("module release configuration without Evidence Index was accepted: %v", err)
	}
}

func TestModuleExposesSourceOwnedMonitoringProvider(t *testing.T) {
	host := newHost(t, "runtime-monitoring")
	binding, err := testFactory(Options{}).OpenModule(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime-monitoring"}, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = binding.Close(t.Context()) })
	bridge, ok := binding.(interface {
		MonitoringProvider() monitoringmodulehost.Provider
	})
	if !ok || bridge.MonitoringProvider() == nil {
		t.Fatalf("Agent module omitted Monitoring Provider bridge: %T", binding)
	}
	provider := bridge.MonitoringProvider()
	if descriptor := provider.Descriptor(); descriptor.Owner != "agent" || descriptor.Topology != "module" || len(descriptor.CapacityKeys) != 5 || len(descriptor.QueueKeys) != 1 {
		t.Fatalf("monitoring descriptor=%+v", descriptor)
	}
	observation, err := provider.Observe(t.Context())
	if err != nil || observation.Validate() != nil || observation.Descriptor.Owner != "agent" {
		t.Fatalf("monitoring observation=%+v err=%v validate=%v", observation, err, observation.Validate())
	}
}

func TestConfiguredConversationModelBacksInteractiveRunnerLocally(t *testing.T) {
	host := newHost(t, "runtime-local-interactive")
	binding, err := testFactory(Options{
		ConversationProvider: toolCapableConversationModelStub{},
		ConversationOptions:  ConversationOptions{ExecutionAuthorizer: allowConversationExecution{}},
	}).OpenModule(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime-local-interactive"}, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = binding.Close(context.Background()) })
	if _, ok := binding.InteractiveRunner().(*provider.ModelInteractiveRunner); !ok {
		t.Fatalf("interactive runner remained external: %T", binding.InteractiveRunner())
	}
	if _, err = binding.InteractiveRunner().Run(t.Context(), agentsdk.InteractiveRequest{}); err == nil || !strings.Contains(err.Error(), "validate Interactive request") {
		t.Fatalf("local interactive runner did not validate the admitted request directly: %v", err)
	}
}
