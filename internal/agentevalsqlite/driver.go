package agentevalsqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/artifactkernel"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	_ "modernc.org/sqlite"
)

type SeedRequest struct {
	SuiteID string
	Split   string
	Case    agenteval.Scenario
}

type Environment struct {
	Database        *sql.DB
	Repository      *agentstore.ConversationStore
	ArtifactContent *artifactkernel.ContentFiles
	DatabasePath    string
	ArtifactPath    string
}

// Adapter owns one category's product workflow. Seed must create only
// arm-neutral pre-execution state. Run executes exactly one arm from a copy of
// that state and returns ungraded facts for CoreChecker.
type Adapter interface {
	Seed(context.Context, *Environment, SeedRequest) (json.RawMessage, error)
	Run(context.Context, *Environment, agenteval.RunRequest, json.RawMessage) (agenteval.DriverResult, error)
}

type seedState struct {
	databasePath string
	artifactPath string
	payload      json.RawMessage
}

// Driver gives every arm one file-backed SQLite database and artifact tree
// copied from the same closed pre-execution seed. It keeps arm databases for
// audit and refuses to overwrite or reuse one execution path.
type Driver struct {
	root     string
	adapters map[string]Adapter
	mu       sync.Mutex
	seeds    map[string]seedState
	runs     map[string]bool
}

func New(root string, adapters map[string]Adapter) (*Driver, error) {
	root = strings.TrimSpace(root)
	if root == "" || len(adapters) == 0 {
		return nil, fmt.Errorf("SQLite evaluation root and adapters are required")
	}
	copyAdapters := make(map[string]Adapter, len(adapters))
	for category, adapter := range adapters {
		category = strings.TrimSpace(category)
		if category == "" || adapter == nil || copyAdapters[category] != nil {
			return nil, fmt.Errorf("SQLite evaluation adapter is invalid")
		}
		copyAdapters[category] = adapter
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create SQLite evaluation root: %w", err)
	}
	return &Driver{root: root, adapters: copyAdapters, seeds: map[string]seedState{}, runs: map[string]bool{}}, nil
}

func NewCore(root string, adapters map[string]Adapter) (*Driver, error) {
	for _, category := range agenteval.CoreCategories {
		if adapters[category] == nil {
			return nil, fmt.Errorf("core SQLite evaluation adapter %s is required", category)
		}
	}
	return New(root, adapters)
}

// NewCoreDriver assembles the complete seven-category development corpus from
// production workflow adapters. Keeping assembly here prevents callers from
// accidentally running a partial registry while believing it is a V01 core
// evaluation.
func NewCoreDriver(root string, authority agentsdk.ConversationAuthority) (*Driver, error) {
	constructors := map[string]func() (Adapter, error){
		"task_contract":           func() (Adapter, error) { return NewTaskContractAdapter(authority) },
		"delegation_selection":    func() (Adapter, error) { return NewDelegationSelectionAdapter(authority) },
		"requirement_change":      func() (Adapter, error) { return NewRequirementChangeAdapter(authority) },
		"disagreement_resolution": func() (Adapter, error) { return NewDisagreementResolutionAdapter(authority) },
		"human_attention":         func() (Adapter, error) { return NewHumanAttentionAdapter(authority) },
		"evidence_progress":       func() (Adapter, error) { return NewEvidenceProgressAdapter(authority) },
		"feedback_improvement":    func() (Adapter, error) { return NewFeedbackImprovementAdapter(authority) },
	}
	adapters := make(map[string]Adapter, len(constructors))
	for _, category := range agenteval.CoreCategories {
		constructor := constructors[category]
		if constructor == nil {
			return nil, fmt.Errorf("core SQLite evaluation adapter constructor %s is required", category)
		}
		adapter, err := constructor()
		if err != nil {
			return nil, fmt.Errorf("construct core SQLite evaluation adapter %s: %w", category, err)
		}
		adapters[category] = adapter
	}
	return NewCore(root, adapters)
}

func (driver *Driver) Run(ctx context.Context, request agenteval.RunRequest) (agenteval.DriverResult, error) {
	if err := ctx.Err(); err != nil {
		return agenteval.DriverResult{}, err
	}
	adapter := driver.adapters[request.Case.Category]
	if adapter == nil {
		return agenteval.DriverResult{}, fmt.Errorf("no SQLite evaluation adapter for category %s", request.Case.Category)
	}
	scenarioIdentity, err := json.Marshal(request.Case)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("encode SQLite evaluation scenario identity: %w", err)
	}
	caseKey := stablePathKey(request.SuiteID, request.Split, request.Case.ID, string(scenarioIdentity))
	runKey := caseKey + "-" + stablePathKey(request.Arm.Arm, request.Arm.ConfigVersion)

	driver.mu.Lock()
	defer driver.mu.Unlock()
	if driver.runs[runKey] {
		return agenteval.DriverResult{}, fmt.Errorf("SQLite evaluation arm %s already ran", request.Arm.Arm)
	}
	seed, exists := driver.seeds[caseKey]
	if !exists {
		var err error
		seed, err = driver.createSeed(ctx, caseKey, adapter, SeedRequest{SuiteID: request.SuiteID, Split: request.Split, Case: request.Case})
		if err != nil {
			return agenteval.DriverResult{}, err
		}
		driver.seeds[caseKey] = seed
	}
	databasePath := filepath.Join(driver.root, runKey+".db")
	artifactPath := filepath.Join(driver.root, runKey+".artifacts")
	if _, err := os.Stat(databasePath); err == nil || !os.IsNotExist(err) {
		return agenteval.DriverResult{}, fmt.Errorf("SQLite evaluation arm path already exists")
	}
	if err := copyFile(seed.databasePath, databasePath); err != nil {
		return agenteval.DriverResult{}, err
	}
	if err := copyTree(seed.artifactPath, artifactPath); err != nil {
		return agenteval.DriverResult{}, err
	}
	environment, closeEnvironment, err := openEnvironment(ctx, databasePath, artifactPath, false)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	result, runErr := adapter.Run(ctx, environment, request, append(json.RawMessage(nil), seed.payload...))
	closeErr := closeEnvironment()
	if runErr != nil {
		return agenteval.DriverResult{}, runErr
	}
	if closeErr != nil {
		return agenteval.DriverResult{}, closeErr
	}
	driver.runs[runKey] = true
	return result, nil
}

func (driver *Driver) createSeed(ctx context.Context, caseKey string, adapter Adapter, request SeedRequest) (seedState, error) {
	databasePath := filepath.Join(driver.root, caseKey+"-seed.db")
	artifactPath := filepath.Join(driver.root, caseKey+"-seed.artifacts")
	if _, err := os.Stat(databasePath); err == nil || !os.IsNotExist(err) {
		return seedState{}, fmt.Errorf("SQLite evaluation seed path already exists")
	}
	environment, closeEnvironment, err := openEnvironment(ctx, databasePath, artifactPath, true)
	if err != nil {
		return seedState{}, err
	}
	payload, seedErr := adapter.Seed(ctx, environment, request)
	if seedErr == nil && !json.Valid(payload) {
		seedErr = fmt.Errorf("SQLite evaluation seed payload is not valid JSON")
	}
	if seedErr == nil {
		_, seedErr = environment.Database.ExecContext(ctx, "PRAGMA journal_mode=DELETE")
	}
	closeErr := closeEnvironment()
	if seedErr != nil {
		return seedState{}, seedErr
	}
	if closeErr != nil {
		return seedState{}, closeErr
	}
	return seedState{databasePath: databasePath, artifactPath: artifactPath, payload: append(json.RawMessage(nil), payload...)}, nil
}

func openEnvironment(ctx context.Context, databasePath, artifactPath string, initialize bool) (*Environment, func() error, error) {
	database, err := sql.Open("sqlite", databasePath)
	if err != nil {
		return nil, nil, err
	}
	database.SetMaxOpenConns(1)
	fail := func(cause error) (*Environment, func() error, error) {
		_ = database.Close()
		return nil, nil, cause
	}
	renderer, err := agentinfra.Renderer("sqlite", "")
	if err != nil {
		return fail(err)
	}
	if initialize {
		if err = agentinfra.EnsureSchema(ctx, database, "sqlite", ""); err != nil {
			return fail(err)
		}
		migration, migrationErr := sharedartifact.SchemaMigrationForDialect(renderer)
		if migrationErr != nil {
			return fail(migrationErr)
		}
		for _, statement := range migration.Statements {
			if _, err = database.ExecContext(ctx, statement); err != nil {
				return fail(err)
			}
		}
	}
	store, err := agentinfra.NewAgentStore(database, renderer, "sqlite", "agent-eval-sqlite")
	if err != nil {
		return fail(err)
	}
	content, err := artifactkernel.NewContentFiles(artifactPath)
	if err != nil {
		return fail(err)
	}
	if err = store.BindArtifactPersistence(sharedartifact.NewSQLStore(database, renderer), content, content); err != nil {
		_ = content.Close()
		return fail(err)
	}
	var once sync.Once
	var closeErr error
	closeEnvironment := func() error {
		once.Do(func() {
			if err := content.Close(); err != nil {
				closeErr = err
			}
			if err := database.Close(); closeErr == nil && err != nil {
				closeErr = err
			}
		})
		return closeErr
	}
	return &Environment{Database: database, Repository: agentstore.NewConversationStore(store), ArtifactContent: content, DatabasePath: databasePath, ArtifactPath: artifactPath}, closeEnvironment, nil
}

func stablePathKey(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:16])
}

func copyFile(source, target string) error {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open SQLite evaluation seed: %w", err)
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create SQLite evaluation arm: %w", err)
	}
	if _, err = io.Copy(output, input); err != nil {
		_ = output.Close()
		return fmt.Errorf("copy SQLite evaluation arm: %w", err)
	}
	if err = output.Sync(); err != nil {
		_ = output.Close()
		return fmt.Errorf("sync SQLite evaluation arm: %w", err)
	}
	if err = output.Close(); err != nil {
		return fmt.Errorf("close SQLite evaluation arm: %w", err)
	}
	return nil
}

func copyTree(source, target string) error {
	if err := os.Mkdir(target, 0o700); err != nil {
		return fmt.Errorf("create SQLite evaluation artifact tree: %w", err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read SQLite evaluation artifact tree: %w", err)
	}
	for _, entry := range entries {
		sourcePath, targetPath := filepath.Join(source, entry.Name()), filepath.Join(target, entry.Name())
		if entry.IsDir() {
			if err = copyTree(sourcePath, targetPath); err != nil {
				return err
			}
			continue
		}
		if err = copyFile(sourcePath, targetPath); err != nil {
			return err
		}
	}
	return nil
}

var _ agenteval.Driver = (*Driver)(nil)
