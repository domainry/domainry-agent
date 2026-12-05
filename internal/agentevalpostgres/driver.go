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

// Driver executes every arm in an isolated schema inside one PostgreSQL
// database. It re-seeds each schema from the same frozen scenario and rejects
// any seed payload drift between arms before execution evidence is returned.
type Driver struct {
	root     string
	dsn      string
	nonce    string
	adapters map[string]coreadapters.Adapter
	models   *coreadapters.EvaluationModelSource

	mu          sync.Mutex
	runs        map[string]bool
	seedDigests map[string]string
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
	if err := ctx.Err(); err != nil {
		return agenteval.DriverResult{}, err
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
	driver.mu.Lock()
	if driver.runs[runKey] {
		driver.mu.Unlock()
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation arm %s already ran", request.Arm.Arm)
	}
	driver.runs[runKey] = true
	driver.mu.Unlock()

	schema := "domainry_eval_" + driver.nonce + "_" + runKey[:16]
	artifactPath := filepath.Join(driver.root, runKey+".artifacts")
	if _, statErr := os.Stat(artifactPath); statErr == nil || !os.IsNotExist(statErr) {
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation artifact path already exists")
	}
	environment, closeEnvironment, err := openEnvironment(ctx, driver.dsn, schema, artifactPath, driver.models)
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
	driver.mu.Lock()
	wantSeed, seen := driver.seedDigests[caseKey]
	if !seen {
		driver.seedDigests[caseKey] = seedSHA256
	}
	driver.mu.Unlock()
	if seen && seedSHA256 != wantSeed {
		return agenteval.DriverResult{}, fmt.Errorf("PostgreSQL evaluation seed drifted between arms for case %s", request.Case.ID)
	}
	result, err = adapter.Run(ctx, environment, request, append(json.RawMessage(nil), snapshot.RuntimeState...))
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	return result, nil
}

func openEnvironment(ctx context.Context, dsn, schema, artifactPath string, models *coreadapters.EvaluationModelSource) (*coreadapters.Environment, func() error, error) {
	connection, err := agentpostgres.OpenConnection(ctx, base.ConnectionOptions{DSN: dsn, Schema: schema})
	if err != nil {
		return nil, nil, fmt.Errorf("open PostgreSQL evaluation schema %s: %w", schema, err)
	}
	renderer, err := agentinfra.Renderer("postgres", schema)
	if err != nil {
		return nil, nil, errors.Join(err, connection.Close())
	}
	quotedSchema := renderer.Identifier(schema)
	var content *artifactkernel.ContentFiles
	var once sync.Once
	var closeErr error
	closeEnvironment := func() error {
		once.Do(func() {
			if content != nil {
				closeErr = errors.Join(closeErr, content.Close())
			}
			dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			closeErr = errors.Join(closeErr, dropSchema(dropCtx, connection.DB, quotedSchema, schema))
			closeErr = errors.Join(closeErr, connection.Close())
		})
		return closeErr
	}
	fail := func(cause error) (*coreadapters.Environment, func() error, error) {
		return nil, nil, errors.Join(cause, closeEnvironment())
	}
	if err = agentinfra.EnsureSchema(ctx, connection.DB, "postgres", schema); err != nil {
		return fail(fmt.Errorf("initialize PostgreSQL evaluation schema: %w", err))
	}
	migration, err := sharedartifact.SchemaMigrationForDialect(renderer)
	if err != nil {
		return fail(err)
	}
	for _, statement := range migration.Statements {
		if _, err = connection.DB.ExecContext(ctx, statement); err != nil {
			return fail(fmt.Errorf("initialize PostgreSQL evaluation artifacts: %w", err))
		}
	}
	store, err := agentinfra.NewAgentStore(connection.DB, renderer, "postgres", "agent-eval-postgres-"+schema)
	if err != nil {
		return fail(err)
	}
	content, err = artifactkernel.NewContentFiles(artifactPath)
	if err != nil {
		return fail(err)
	}
	if err = store.BindArtifactPersistence(sharedartifact.NewSQLStore(connection.DB, renderer), content, content); err != nil {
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
		Database: connection.DB, Repository: repository, ArtifactContent: content, Models: models,
		DatabaseSchema: schema, ArtifactPath: artifactPath,
	}, closeEnvironment, nil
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
