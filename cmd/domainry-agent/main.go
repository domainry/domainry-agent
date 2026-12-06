package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	modeladapter "github.com/domainry/domainry-agent/internal/adapters/model"
	provider "github.com/domainry/domainry-agent/internal/adapters/model"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	saashost "github.com/domainry/domainry-agent/internal/assembly/saas"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	agentpersistence "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	agentmonitoring "github.com/domainry/domainry-agent/internal/monitoring"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-agent/internal/releaseartifact"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	server "github.com/domainry/domainry-agent/internal/transport/http/saas"
	"github.com/domainry/domainry-foundation/logging"
	"github.com/domainry/domainry-foundation/processhost"
	"github.com/domainry/domainry-foundation/telemetry"
	identityremote "github.com/domainry/domainry-identity-sdk/remote"
	monitoringsdk "github.com/domainry/domainry-monitoring-sdk"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
	monitoringtargethttp "github.com/domainry/domainry-monitoring-sdk/targethttp"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

func main() {
	if run() != nil {
		os.Exit(1)
	}
}

func run() (runErr error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	observability, err := processhost.Open(ctx, processhost.Config{ServiceName: "domainry-agent"})
	if err != nil {
		return err
	}
	started := false
	startupFailure := logging.Failure{Stage: "configuration_validate"}
	defer func() {
		if !started && runErr != nil {
			observability.StartFailed(context.Background(), runErr, startupFailure)
			runErr = errors.Join(runErr, observability.Close(context.Background(), nil))
			return
		}
		runErr = observability.Finish(context.Background(), nil, runErr)
	}()
	driver := strings.ToLower(strings.TrimSpace(os.Getenv("AGENT_SAAS_DB_DRIVER")))
	if driver == "" {
		driver = "sqlite"
	}
	dsn := strings.TrimSpace(os.Getenv("AGENT_SAAS_DB_DSN"))
	if dsn == "" && driver == "sqlite" {
		dsn = "agent.db"
	}
	if dsn == "" {
		return errors.New("AGENT_SAAS_DB_DSN is required")
	}
	sqlDriver := driver
	if driver == "postgres" || driver == "postgresql" {
		sqlDriver = "pgx"
	}
	startupFailure = logging.Failure{Stage: "database_initialize", Dependency: "agent_database"}
	database, err := telemetry.OpenObservedSQL(sqlDriver, dsn, "runtime", nil)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, database.Close()) }()
	if err := database.PingContext(context.Background()); err != nil {
		return err
	}
	schema := strings.TrimSpace(os.Getenv("AGENT_SAAS_DB_SCHEMA"))
	if err := agentpersistence.EnsureSchema(context.Background(), database, driver, schema); err != nil {
		return err
	}
	renderer, err := agentpersistence.Renderer(driver, schema)
	if err != nil {
		return err
	}
	installationID := strings.TrimSpace(os.Getenv("AGENT_SAAS_RUNTIME_ID"))
	if installationID == "" {
		installationID = "domainry-agent"
	}
	store, err := agentpersistence.NewAgentStore(database, renderer, driver, installationID)
	if err != nil {
		return err
	}
	startupFailure = logging.Failure{Stage: "module_assembly"}
	// The signal context initiates shutdown but must not cancel workers before
	// admission is closed and Drain has waited for their durable boundaries.
	// Keep process-scoped values while giving the assembled service an explicit
	// lifecycle that is ended by Drain/Close instead of the OS signal edge.
	serviceCtx, stopService := context.WithCancel(context.WithoutCancel(ctx))
	defer stopService()
	service, closeService, err := openService(serviceCtx, store)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, closeService()) }()
	monitoringStore, err := assembleConversationStore(store)
	if err != nil {
		return err
	}
	var persistenceSource agentmonitoring.PersistenceSource = monitoringStore
	var conversationSource agentmonitoring.RuntimeSource
	if conversations, ok := service.Conversations().(*agentapplication.ConversationService); ok {
		persistenceSource = conversations
		conversationSource = conversations
	}
	staticRuntime := monitoringmodel.RuntimeSnapshot{}
	if service.LegacyExecutionConfigured() {
		staticRuntime.ModelConfigured, staticRuntime.ModelReady = true, true
		staticRuntime.ToolsConfigured, staticRuntime.ToolsReady = true, true
	}
	monitoringProvider, err := agentmonitoring.NewProvider(agentmonitoring.Sources{
		Persistence:  persistenceSource,
		Conversation: func() agentmonitoring.RuntimeSource { return conversationSource },
		Static:       staticRuntime,
	}, "saas")
	if err != nil {
		return err
	}
	if err = observability.RegisterMetricsProvider(monitoringProvider); err != nil {
		return err
	}
	operationsToken := strings.TrimSpace(os.Getenv("AGENT_SAAS_OPERATIONS_ACCESS_TOKEN"))
	if operationsToken == "" {
		return errors.New("AGENT_SAAS_OPERATIONS_ACCESS_TOKEN is required")
	}
	monitoringHost := agentMonitoringHost{
		identity: monitoringcontract.Identity{ServiceName: "domainry-agent", ServiceVersion: strings.TrimSpace(os.Getenv("DOMAINRY_SERVICE_VERSION"))},
		provider: monitoringProvider,
	}
	if monitoringHost.identity.ServiceVersion == "" {
		monitoringHost.identity.ServiceVersion = "dev"
	}
	monitoringTarget, err := monitoringtargethttp.New(monitoringtargethttp.Config{
		Application: monitoringsdk.ApplicationRef{RuntimeID: installationID}, Host: monitoringHost, Token: operationsToken,
	})
	if err != nil {
		return err
	}
	address := strings.TrimSpace(os.Getenv("AGENT_SAAS_ADDRESS"))
	if address == "" {
		address = ":8090"
	}
	admission := newDeployAdmissionGate(service.Handler())
	handler := agentHTTPHandler(admission, monitoringTarget.Routes(), observability)
	httpServer := &http.Server{Addr: address, Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 130 * time.Second, WriteTimeout: 130 * time.Second, IdleTimeout: 60 * time.Second}
	startupFailure = logging.Failure{Stage: "listener_bind", Dependency: "public_listener"}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- httpServer.Serve(listener) }()
	started = true
	observability.Started(ctx, map[string]any{"listener_group": "public"})
	select {
	case err := <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		observability.Stopping(context.Background(), map[string]any{"reason": "signal"})
		admission.Stop()
		drainCtx, cancelDrain := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		admissionErr := admission.Wait(drainCtx)
		drainErr := service.Drain(drainCtx)
		cancelDrain()
		shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		shutdownErr := httpServer.Shutdown(shutdownCtx)
		cancelShutdown()
		return errors.Join(admissionErr, drainErr, shutdownErr)
	}
}

type deployAdmissionGate struct {
	next     http.Handler
	mu       sync.Mutex
	stopping bool
	active   int
	idle     chan struct{}
}

func newDeployAdmissionGate(next http.Handler) *deployAdmissionGate {
	if next == nil {
		next = http.NotFoundHandler()
	}
	return &deployAdmissionGate{next: next, idle: closedDeploySignal()}
}

func (gate *deployAdmissionGate) Stop() {
	if gate != nil {
		gate.mu.Lock()
		gate.stopping = true
		gate.mu.Unlock()
	}
}

func (gate *deployAdmissionGate) Wait(ctx context.Context) error {
	if gate == nil || ctx == nil {
		return fmt.Errorf("deploy admission drain is unavailable")
	}
	gate.mu.Lock()
	idle := gate.idle
	gate.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for in-flight public requests: %w", ctx.Err())
	}
}

func (gate *deployAdmissionGate) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if gate == nil || !gate.begin() {
		response.Header().Set("Retry-After", "5")
		response.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer gate.end()
	gate.next.ServeHTTP(response, request)
}

func (gate *deployAdmissionGate) begin() bool {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.stopping {
		return false
	}
	if gate.active == 0 {
		gate.idle = make(chan struct{})
	}
	gate.active++
	return true
}

func (gate *deployAdmissionGate) end() {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.active--
	if gate.active == 0 {
		close(gate.idle)
	}
}

func closedDeploySignal() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

type agentMonitoringHost struct {
	identity monitoringcontract.Identity
	provider monitoringmodulehost.Provider
}

func (host agentMonitoringHost) Identity() monitoringcontract.Identity { return host.identity }
func (host agentMonitoringHost) Providers() []monitoringmodulehost.Provider {
	return []monitoringmodulehost.Provider{host.provider}
}

func agentHTTPHandler(public, operations http.Handler, observability *processhost.Host) http.Handler {
	if public == nil {
		public = http.NotFoundHandler()
	}
	if operations == nil {
		operations = http.NotFoundHandler()
	}
	if observability != nil {
		public = observability.Handler("public", public)
		operations = observability.Handler("ops", operations)
	}
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/metrics", monitoringsdk.InternalDescriptorPath, monitoringsdk.InternalSnapshotPath:
			operations.ServeHTTP(response, request)
		default:
			public.ServeHTTP(response, request)
		}
	})
}

// openService is shared by the executable and startup acceptance tests. A
// Conversation deployment does not construct or validate the legacy runner.
func openService(ctx context.Context, store *agentstore.Store) (*server.Server, func() error, error) {
	closeService := func() error { return nil }
	saasKey := strings.TrimSpace(os.Getenv("AGENT_SAAS_API_KEY"))
	if saasKey == "" {
		return nil, closeService, errors.New("AGENT_SAAS_API_KEY is required")
	}
	config := server.Config{APIKey: saasKey}
	baseURL, apiKey, rawID := strings.TrimSpace(os.Getenv("AGENT_HTTP_BASE_URL")), strings.TrimSpace(os.Getenv("AGENT_HTTP_API_KEY")), strings.TrimSpace(os.Getenv("AGENT_HTTP_AGENT_ID"))
	if baseURL != "" || apiKey != "" || rawID != "" {
		agentID, err := strconv.Atoi(rawID)
		if err != nil {
			return nil, closeService, errors.New("AGENT_HTTP_AGENT_ID must be a positive integer when legacy provider is configured")
		}
		runner := provider.New(provider.Config{BaseURL: baseURL, APIKey: apiKey, AgentID: agentID, Timeout: 120 * time.Second})
		if err := runner.Validate(); err != nil {
			return nil, closeService, err
		}
		repositories := agentstore.NewRepositories(store)
		taskProjectors, projectorErr := agentstore.TaskHarnessProjectionHandlers(repositories.TaskRunStore())
		if projectorErr != nil {
			return nil, closeService, projectorErr
		}
		if projectorErr = repositories.TaskRunStore().BindHarnessProjectionHandlers(taskProjectors...); projectorErr != nil {
			return nil, closeService, projectorErr
		}
		config.Runner, config.Interactive = runner, runner
		config.DialogState = agentapplication.NewDialogStateService(repositories.AgentStateRepository())
		config.Repositories, config.Lifecycle = repositories, repositories.AgentLifecycleRepository()
	}
	runtimeID := strings.TrimSpace(os.Getenv("AGENT_SAAS_RUNTIME_ID"))
	modelConfig := provider.ConversationModelConfigFromEnvironment()
	if runtimeID == "" && modelConfig.Configured() {
		return nil, closeService, errors.New("AGENT_SAAS_RUNTIME_ID is required for conversations")
	}
	if runtimeID != "" {
		var model agentsdk.ConversationModel
		if modelConfig.Configured() {
			factories, factoryErr := modeladapter.NewFactoryRegistry(modeladapter.NewHTTPFactory())
			if factoryErr != nil {
				return nil, closeService, factoryErr
			}
			configured, err := factories.NewModelAdapter(modelConfig)
			if err != nil {
				return nil, closeService, err
			}
			model = configured
		}
		identity, err := saashost.OpenConversationIdentity(context.Background(), runtimeID, identityremote.ConfigFromEnvironment())
		if err != nil {
			return nil, closeService, err
		}
		options, err := conversationOptionsFromEnvironment()
		if err != nil {
			return nil, closeService, errors.Join(err, identity.Close(context.Background()))
		}
		options.ReleaseDigest, err = registerStandaloneReleaseManifest(context.Background(), store, options.ReleaseDigest)
		if err != nil {
			return nil, closeService, errors.Join(err, identity.Close(context.Background()))
		}
		options.ExecutionAuthorizer = identity
		conversationStore, storeErr := assembleConversationStore(store)
		if storeErr != nil {
			return nil, closeService, errors.Join(storeErr, identity.Close(context.Background()))
		}
		conversations, err := conversationassembly.NewService(ctx, conversationStore, model, runtimeID, options)
		if err != nil {
			return nil, closeService, errors.Join(err, identity.Close(context.Background()))
		}
		closeService = func() error {
			return errors.Join(conversations.Close(), identity.Close(context.Background()))
		}
		config.Conversations, config.ConversationRuntimeID = conversations, runtimeID
		config.ConversationTenantID = identity.TenantID()
	}
	if config.Runner == nil && config.Conversations == nil {
		return nil, closeService, errors.New("configure conversations or the legacy Agent provider")
	}
	service, err := server.New(config)
	if err != nil {
		err = errors.Join(err, closeService())
	}
	return service, closeService, err
}

func assembleConversationStore(store *agentstore.Store) (*agentstore.ConversationStore, error) {
	repository := agentstore.NewConversationStore(store)
	projectors, err := agentstore.ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		return nil, err
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		return nil, err
	}
	return repository, nil
}

func conversationOptionsFromEnvironment() (agentapplication.ConversationOptions, error) {
	var options agentapplication.ConversationOptions
	if raw := strings.TrimSpace(os.Getenv("AGENT_RELEASE_MANIFEST_DIGEST")); raw != "" {
		options.ReleaseDigest = harness.Digest(raw)
		if !options.ReleaseDigest.Valid() {
			return options, errors.New("AGENT_RELEASE_MANIFEST_DIGEST must be a lowercase SHA-256 digest")
		}
	}
	integers := []struct {
		name   string
		target *int
	}{
		{"AGENT_CONVERSATION_WORKERS", &options.Workers},
		{"AGENT_CONVERSATION_MAX_QUEUED_PER_USER", &options.MaxQueuedPerUser},
		{"AGENT_CONVERSATION_MAX_QUEUED_PER_TENANT", &options.MaxQueuedPerTenant},
		{"AGENT_CONVERSATION_MAX_RUNNING_PER_USER", &options.MaxRunningPerUser},
		{"AGENT_CONVERSATION_MAX_RUNNING_PER_TENANT", &options.MaxRunningPerTenant},
		{"AGENT_CONVERSATION_MODEL_MAX_ATTEMPTS", &options.MaxModelAttempts},
	}
	for _, item := range integers {
		raw := strings.TrimSpace(os.Getenv(item.name))
		if raw == "" {
			continue
		}
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 {
			return options, errors.New(item.name + " must be a positive integer")
		}
		*item.target = value
	}
	durations := []struct {
		name   string
		target *time.Duration
	}{
		{"AGENT_CONVERSATION_RUN_TIMEOUT", &options.RunTimeout},
		{"AGENT_CONVERSATION_EXTERNAL_CALL_TIMEOUT", &options.ExternalCallTimeout},
		{"AGENT_CONVERSATION_MODEL_RETRY_BASE_DELAY", &options.ModelRetryBaseDelay},
		{"AGENT_CONVERSATION_MODEL_RETRY_MAX_DELAY", &options.ModelRetryMaxDelay},
	}
	for _, item := range durations {
		raw := strings.TrimSpace(os.Getenv(item.name))
		if raw == "" {
			continue
		}
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			return options, errors.New(item.name + " must be a positive duration")
		}
		*item.target = value
	}
	return options, nil
}

func registerStandaloneReleaseManifest(ctx context.Context, store *agentstore.Store, configured harness.Digest) (harness.Digest, error) {
	path := strings.TrimSpace(os.Getenv("AGENT_RELEASE_MANIFEST_FILE"))
	sourcePath := strings.TrimSpace(os.Getenv("AGENT_RELEASE_SOURCE_MANIFEST_FILE"))
	provenancePath := strings.TrimSpace(os.Getenv("AGENT_RELEASE_BUILD_PROVENANCE_FILE"))
	evidenceIndexPath := strings.TrimSpace(os.Getenv("AGENT_RELEASE_EVIDENCE_INDEX_FILE"))
	gatePath := strings.TrimSpace(os.Getenv("AGENT_RELEASE_GATE_REPORT_FILE"))
	if path == "" {
		if configured != "" || sourcePath != "" || provenancePath != "" || evidenceIndexPath != "" || gatePath != "" {
			return "", errors.New("AGENT_RELEASE_MANIFEST_FILE is required with release digest, Source Manifest, Build Provenance, Evidence Index, or gate report configuration")
		}
		return harness.DevelopmentReleaseDigest(), nil
	}
	if sourcePath == "" || provenancePath == "" || evidenceIndexPath == "" || gatePath == "" {
		return "", errors.New("AGENT_RELEASE_SOURCE_MANIFEST_FILE, AGENT_RELEASE_BUILD_PROVENANCE_FILE, AGENT_RELEASE_EVIDENCE_INDEX_FILE and AGENT_RELEASE_GATE_REPORT_FILE are required with AGENT_RELEASE_MANIFEST_FILE")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read Release Manifest %s: %w", path, err)
	}
	var manifest releasegovernance.Manifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return "", fmt.Errorf("decode Release Manifest %s: %w", path, err)
	}
	digest := harness.Digest(manifest.Digest())
	if configured != "" && configured != digest {
		return "", fmt.Errorf("configured Release Manifest digest does not match %s", path)
	}
	source, err := releaseartifact.DecodeSourceManifestFile(sourcePath)
	if err != nil {
		return "", err
	}
	provenance, err := releaseartifact.DecodeBuildProvenanceFile(provenancePath)
	if err != nil {
		return "", err
	}
	evidenceIndex, err := releaseartifact.DecodeEvidenceIndexFile(evidenceIndexPath)
	if err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve running Agent binary: %w", err)
	}
	if err = (releaseartifact.ReleaseManifestVerifier{}).Verify(manifest, source, provenance, evidenceIndex, executable); err != nil {
		return "", fmt.Errorf("verify running Release Manifest: %w", err)
	}
	gateRaw, err := os.ReadFile(gatePath)
	if err != nil {
		return "", fmt.Errorf("read Continuous Gate report %s: %w", gatePath, err)
	}
	report, err := agenteval.DecodeContinuousGateReport(gateRaw)
	if err != nil {
		return "", fmt.Errorf("decode Continuous Gate report %s: %w", gatePath, err)
	}
	quality, err := agenteval.NewReleaseQualityAttestation(manifest, report)
	if err != nil {
		return "", fmt.Errorf("bind Continuous Gate report to Release Manifest: %w", err)
	}
	if !quality.Passed() {
		return "", fmt.Errorf("Continuous Gate report for Release %s did not pass", manifest.Digest())
	}
	if err = agentstore.NewReleaseManifestStore(store).RegisterEvaluated(ctx, manifest, quality); err != nil {
		return "", fmt.Errorf("register evaluated Release Manifest: %w", err)
	}
	return digest, nil
}
