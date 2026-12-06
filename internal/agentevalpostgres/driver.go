package agentevalpostgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/agenteval"
	coreadapters "github.com/domainry/domainry-agent/internal/agentevalsqlite"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/base"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/artifactkernel"
	agentpostgres "github.com/domainry/domainry-agent/internal/infrastructure/persistence/postgres"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	"github.com/jackc/pgx/v5/pgconn"
)

const DSNEnvironment = "DOMAINRY_EVAL_POSTGRES_DSN"

// Driver executes one suite repeat in one reusable PostgreSQL schema. Runs are
// sequential and each starts with one set-based TRUNCATE of every installed
// table, so case/arm data remains isolated without repeatedly creating and
// dropping the complete schema. Close drops the schema once at suite exit.
type Driver struct {
	root     string
	dsn      string
	nonce    string
	adapters map[string]coreadapters.Adapter
	models   *coreadapters.EvaluationModelSource

	mu          sync.Mutex
	workspace   *evaluationSchema
	closed      bool
	closeErr    error
	runs        map[string]bool
	seedDigests map[string]string
}

type evaluationSchema struct {
	schema         string
	quotedSchema   string
	connection     *base.Connection
	renderer       modulehost.Dialect
	resetStatement string
}

func NewCoreDriver(root, dsn string, authority agentsdk.ConversationAuthority, models *coreadapters.EvaluationModelSource) (*Driver, error) {
	constructors := map[string]func() (coreadapters.Adapter, error){
		"task_contract":           func() (coreadapters.Adapter, error) { return coreadapters.NewTaskContractAdapter(authority) },
		"delegation_selection":    func() (coreadapters.Adapter, error) { return coreadapters.NewDelegationSelectionAdapter(authority) },
		"requirement_change":      func() (coreadapters.Adapter, error) { return coreadapters.NewRequirementChangeAdapter(authority) },
		"disagreement_resolution": func() (coreadapters.Adapter, error) { return coreadapters.NewDisagreementResolutionAdapter(authority) },
		"human_attention":         func() (coreadapters.Adapter, error) { return coreadapters.NewHumanAttentionAdapter(authority) },
		"evidence_progress":       func() (coreadapters.Adapter, error) { return coreadapters.NewEvidenceProgressAdapter(authority) },
		"feedback_improvement":    func() (coreadapters.Adapter, error) { return coreadapters.NewFeedbackImprovementAdapter(authority) },
	}
	adapters := make(map[string]coreadapters.Adapter, len(constructors))
	for _, category := range agenteval.CoreCategories {
		adapter, err := constructors[category]()
		if err != nil {
			return nil, fmt.Errorf("construct core PostgreSQL evaluation adapter %s: %w", category, err)
		}
		adapters[category] = adapter
	}
	return New(root, dsn, adapters, models)
}

func New(root, dsn string, adapters map[string]coreadapters.Adapter, models *coreadapters.EvaluationModelSource) (*Driver, error) {
	root, dsn = strings.TrimSpace(root), strings.TrimSpace(dsn)
	if root == "" || dsn == "" || len(adapters) == 0 || models == nil {
		return nil, fmt.Errorf("PostgreSQL evaluation root, DSN, adapters, and model source are required")
	}
	copyAdapters := make(map[string]coreadapters.Adapter, len(adapters))
	for category, adapter := range adapters {
		category = strings.TrimSpace(category)
		if category == "" || adapter == nil || copyAdapters[category] != nil {
			return nil, fmt.Errorf("PostgreSQL evaluation adapter is invalid")
		}
		copyAdapters[category] = adapter
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create PostgreSQL evaluation root: %w", err)
	}
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, fmt.Errorf("generate PostgreSQL evaluation namespace: %w", err)
	}
	return &Driver{
		root: root, dsn: dsn, nonce: hex.EncodeToString(random[:]), adapters: copyAdapters, models: models,
		runs: make(map[string]bool), seedDigests: make(map[string]string),
	}, nil
}

func (driver *Driver) Run(ctx context.Context, request agenteval.RunRequest) (result agenteval.DriverResult, returnErr error) {
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return agenteval.DriverResult{}, err
	}
	if driver.closed {
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation Driver is closed")
	}
	adapter := driver.adapters[request.Case.Category]
	if adapter == nil {
		return agenteval.DriverResult{}, fmt.Errorf("no PostgreSQL evaluation adapter for category %s", request.Case.Category)
	}
	identity, err := json.Marshal(request.Case)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("encode PostgreSQL evaluation scenario identity: %w", err)
	}
	caseKey := stableKey(request.SuiteID, request.Split, request.Case.ID, string(identity))
	runKey := stableKey(caseKey, request.Arm.Arm, request.Arm.ConfigVersion)
	if driver.runs[runKey] {
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation arm %s already ran", request.Arm.Arm)
	}
	driver.runs[runKey] = true

	artifactPath := filepath.Join(driver.root, runKey+".artifacts")
	if _, statErr := os.Stat(artifactPath); statErr == nil || !os.IsNotExist(statErr) {
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation artifact path already exists")
	}
	workspace, err := driver.openWorkspace(ctx)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	environment, closeEnvironment, err := workspace.openEnvironment(ctx, artifactPath, driver.models)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, closeEnvironment()) }()
	snapshot, err := adapter.Seed(ctx, environment, coreadapters.SeedRequest{SuiteID: request.SuiteID, Split: request.Split, Repeat: request.Repeat, Arm: request.Arm, Case: request.Case})
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("seed PostgreSQL evaluation case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err)
	}
	seedSHA256, err := snapshot.ComparisonSHA256()
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("validate PostgreSQL evaluation seed for case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err)
	}
	wantSeed, seen := driver.seedDigests[caseKey]
	if !seen {
		driver.seedDigests[caseKey] = seedSHA256
	}
	if seen && seedSHA256 != wantSeed {
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation seed drifted between arms for case %s", request.Case.ID)
	}
	result, err = adapter.Run(ctx, environment, request, append(json.RawMessage(nil), snapshot.RuntimeState...))
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	return result, nil
}

func (driver *Driver) openWorkspace(ctx context.Context) (*evaluationSchema, error) {
	if driver.workspace != nil {
		return driver.workspace, nil
	}
	schema := "domainry_eval_" + driver.nonce
	workspace, err := openEvaluationSchema(ctx, driver.dsn, schema)
	if err != nil {
		return nil, err
	}
	driver.workspace = workspace
	return workspace, nil
}

func openEvaluationSchema(ctx context.Context, dsn, schema string) (_ *evaluationSchema, returnErr error) {
	connection, err := agentpostgres.OpenConnection(ctx, base.ConnectionOptions{DSN: dsn, Schema: schema})
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL evaluation schema %s: %w", schema, err)
	}
	workspace := &evaluationSchema{schema: schema, connection: connection}
	defer func() {
		if returnErr != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			returnErr = errors.Join(returnErr, workspace.Close(cleanupCtx))
		}
	}()
	renderer, err := agentinfra.Renderer("postgres", schema)
	if err != nil {
		return nil, fmt.Errorf("initialize PostgreSQL evaluation renderer: %w", err)
	}
	workspace.renderer = renderer
	workspace.quotedSchema = renderer.Identifier(schema)
	if err = agentinfra.EnsureSchema(ctx, connection.DB, "postgres", schema); err != nil {
		return nil, fmt.Errorf("initialize PostgreSQL evaluation schema: %w", err)
	}
	migration, err := sharedartifact.SchemaMigrationForDialect(renderer)
	if err != nil {
		return nil, fmt.Errorf("build PostgreSQL evaluation artifact migration: %w", err)
	}
	for statementIndex, statement := range migration.Statements {
		if _, err = connection.DB.ExecContext(ctx, statement); err != nil {
			return nil, fmt.Errorf("initialize PostgreSQL evaluation artifacts statement %d: %w", statementIndex+1, err)
		}
	}
	workspace.resetStatement, err = buildResetStatement(ctx, connection.DB, renderer, schema)
	if err != nil {
		return nil, err
	}
	return workspace, nil
}

func (workspace *evaluationSchema) openEnvironment(ctx context.Context, artifactPath string, models *coreadapters.EvaluationModelSource) (*coreadapters.Environment, func() error, error) {
	if workspace == nil || workspace.connection == nil || workspace.connection.DB == nil || workspace.renderer == nil || strings.TrimSpace(workspace.resetStatement) == "" {
		return nil, nil, fmt.Errorf("PostgreSQL evaluation schema workspace is incomplete")
	}
	if _, err := workspace.connection.DB.ExecContext(ctx, workspace.resetStatement); err != nil {
		return nil, nil, fmt.Errorf("reset PostgreSQL evaluation schema %s: %w", workspace.schema, err)
	}
	content, err := artifactkernel.NewContentFiles(artifactPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open PostgreSQL evaluation artifact content: %w", err)
	}
	var once sync.Once
	var closeErr error
	closeEnvironment := func() error {
		once.Do(func() {
			if err := content.Close(); err != nil {
				closeErr = fmt.Errorf("close PostgreSQL evaluation artifact content: %w", err)
			}
		})
		return closeErr
	}
	fail := func(cause error) (*coreadapters.Environment, func() error, error) {
		return nil, nil, errors.Join(cause, closeEnvironment())
	}
	store, err := agentinfra.NewAgentStore(workspace.connection.DB, workspace.renderer, "postgres", "agent-eval-postgres-"+workspace.schema)
	if err != nil {
		return fail(err)
	}
	if err = store.BindArtifactPersistence(sharedartifact.NewSQLStore(workspace.connection.DB, workspace.renderer), content, content); err != nil {
		return fail(err)
	}
	repository := agentstore.NewConversationStore(store)
	projectors, err := agentstore.ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		return fail(fmt.Errorf("compile PostgreSQL evaluation Conversation Harness projectors: %w", err))
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		return fail(fmt.Errorf("bind PostgreSQL evaluation Conversation Harness projectors: %w", err))
	}
	return &coreadapters.Environment{
		Database: workspace.connection.DB, Repository: repository, ArtifactContent: content, Models: models,
		DatabaseSchema: workspace.schema, ArtifactPath: artifactPath,
	}, closeEnvironment, nil
}

func buildResetStatement(ctx context.Context, database *sql.DB, renderer modulehost.Dialect, schema string) (_ string, returnErr error) {
	rows, err := database.QueryContext(ctx, "SELECT tablename FROM pg_tables WHERE schemaname = $1 ORDER BY tablename", schema)
	if err != nil {
		return "", fmt.Errorf("list PostgreSQL evaluation tables: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close PostgreSQL evaluation table rows: %w", err))
		}
	}()
	tables := make([]string, 0, 64)
	for rows.Next() {
		var table string
		if err = rows.Scan(&table); err != nil {
			return "", fmt.Errorf("scan PostgreSQL evaluation table: %w", err)
		}
		tables = append(tables, renderer.Identifier(schema)+"."+renderer.Identifier(table))
	}
	if err = rows.Err(); err != nil {
		return "", fmt.Errorf("iterate PostgreSQL evaluation tables: %w", err)
	}
	if len(tables) == 0 {
		return "", fmt.Errorf("PostgreSQL evaluation schema %s has no tables", schema)
	}
	return "TRUNCATE TABLE " + strings.Join(tables, ", ") + " RESTART IDENTITY CASCADE", nil
}

func (driver *Driver) Close(ctx context.Context) error {
	if driver == nil {
		return nil
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if driver.closed {
		return driver.closeErr
	}
	driver.closed = true
	if driver.workspace != nil {
		driver.closeErr = driver.workspace.Close(ctx)
		driver.workspace = nil
	}
	return driver.closeErr
}

func (workspace *evaluationSchema) Close(ctx context.Context) error {
	if workspace == nil || workspace.connection == nil {
		return nil
	}
	if ctx == nil {
		return fmt.Errorf("close PostgreSQL evaluation schema requires a context")
	}
	closeErr := dropSchema(ctx, workspace.connection.DB, workspace.quotedSchema, workspace.schema)
	closeErr = errors.Join(closeErr, workspace.connection.Close())
	workspace.connection = nil
	return closeErr
}

func dropSchema(ctx context.Context, database interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, quotedSchema, schema string) error {
	statement := "DROP SCHEMA IF EXISTS " + quotedSchema + " CASCADE"
	var lastErr error
	for {
		if _, err := database.ExecContext(ctx, statement); err == nil {
			return nil
		} else {
			lastErr = fmt.Errorf("drop PostgreSQL evaluation schema %s: %w", schema, err)
			if !transientPostgreSQLCleanupError(err) {
				return lastErr
			}
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return errors.Join(lastErr, fmt.Errorf("wait for PostgreSQL evaluation schema cleanup: %w", ctx.Err()))
		case <-timer.C:
		}
	}
}

func transientPostgreSQLCleanupError(err error) bool {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return strings.HasPrefix(postgresError.Code, "08") || postgresError.Code == "57P01" || postgresError.Code == "57P02" || postgresError.Code == "57P03"
	}
	return pgconn.SafeToRetry(err) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}

func stableKey(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:16])
}

var _ agenteval.Driver = (*Driver)(nil)
var _ agenteval.ManagedDriver = (*Driver)(nil)
