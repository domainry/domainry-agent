package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	saashost "github.com/domainry/domainry-agent/internal/assembly/saas"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	agentpersistence "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/infrastructure/provider"
	agentmonitoring "github.com/domainry/domainry-agent/internal/monitoring"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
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
	defer database.Close()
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
	service, closeService, err := openService(store)
	if err != nil {
		return err
	}
	defer closeService()
	var persistenceSource agentmonitoring.PersistenceSource = agentstore.NewConversationStore(store)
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
	handler := agentHTTPHandler(service.Handler(), monitoringTarget.Routes(), observability)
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
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	}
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
func openService(store *agentstore.Store) (*server.Server, func(), error) {
	closeService := func() {}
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
			configured, err := provider.NewConversationModel(modelConfig)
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
			_ = identity.Close(context.Background())
			return nil, closeService, err
		}
		options.ExecutionAuthorizer = identity
		conversations, err := conversationassembly.NewService(agentstore.NewConversationStore(store), model, runtimeID, options)
		if err != nil {
			_ = identity.Close(context.Background())
			return nil, closeService, err
		}
		closeService = func() {
			conversations.Close()
			_ = identity.Close(context.Background())
		}
		config.Conversations, config.ConversationRuntimeID = conversations, runtimeID
		config.ConversationWorkspaceID = identity.WorkspaceID()
	}
	if config.Runner == nil && config.Conversations == nil {
		return nil, closeService, errors.New("configure conversations or the legacy Agent provider")
	}
	service, err := server.New(config)
	if err != nil {
		closeService()
	}
	return service, closeService, err
}

func conversationOptionsFromEnvironment() (agentapplication.ConversationOptions, error) {
	var options agentapplication.ConversationOptions
	integers := []struct {
		name   string
		target *int
	}{
		{"AGENT_CONVERSATION_WORKERS", &options.Workers},
		{"AGENT_CONVERSATION_MAX_QUEUED_PER_USER", &options.MaxQueuedPerUser},
		{"AGENT_CONVERSATION_MAX_QUEUED_PER_WORKSPACE", &options.MaxQueuedPerWorkspace},
		{"AGENT_CONVERSATION_MAX_RUNNING_PER_USER", &options.MaxRunningPerUser},
		{"AGENT_CONVERSATION_MAX_RUNNING_PER_WORKSPACE", &options.MaxRunningPerWorkspace},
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
