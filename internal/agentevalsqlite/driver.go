package agentevalsqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	Repeat  int
	Arm     agenteval.ArmPlan
	Case    agenteval.Scenario
}

type Environment struct {
	Database        *sql.DB
	Repository      *agentstore.ConversationStore
	ArtifactContent *artifactkernel.ContentFiles
	Models          *EvaluationModelSource
	DatabasePath    string
	DatabaseSchema  string
	ArtifactPath    string
}

// SeedSnapshot separates the environment-local handles needed to execute one
// arm from the arm-neutral business state used to prove that independently
// seeded PostgreSQL arms started from the same scenario. RuntimeState may
// contain generated database IDs; ComparableState must not.
type SeedSnapshot struct {
	RuntimeState    json.RawMessage
	ComparableState json.RawMessage
}

func NewSeedSnapshot(runtimeState, comparableState any) (*SeedSnapshot, error) {
	runtimeJSON, err := json.Marshal(runtimeState)
	if err != nil {
		return nil, fmt.Errorf("encode evaluation seed runtime state: %w", err)
	}
	comparableJSON, err := json.Marshal(comparableState)
	if err != nil {
		return nil, fmt.Errorf("encode evaluation seed comparable state: %w", err)
	}
	snapshot := &SeedSnapshot{RuntimeState: runtimeJSON, ComparableState: comparableJSON}
	if err = snapshot.Validate(); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func (snapshot *SeedSnapshot) Validate() error {
	if snapshot == nil {
		return fmt.Errorf("evaluation seed snapshot is required")
	}
	if len(snapshot.RuntimeState) == 0 || !json.Valid(snapshot.RuntimeState) || string(snapshot.RuntimeState) == "null" {
		return fmt.Errorf("evaluation seed runtime state is not valid JSON")
	}
	if len(snapshot.ComparableState) == 0 || !json.Valid(snapshot.ComparableState) || string(snapshot.ComparableState) == "null" {
		return fmt.Errorf("evaluation seed comparable state is not valid JSON")
	}
	return nil
}

func (snapshot *SeedSnapshot) ComparisonSHA256() (string, error) {
	if err := snapshot.Validate(); err != nil {
		return "", err
	}
	digest := sha256.Sum256(snapshot.ComparableState)
	return hex.EncodeToString(digest[:]), nil
}

// Adapter owns one category's product workflow. Seed must create only
// arm-neutral pre-execution state. Run executes exactly one arm from a copy of
// that state and returns ungraded facts for CoreChecker.
type Adapter interface {
	Seed(context.Context, *Environment, SeedRequest) (*SeedSnapshot, error)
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
	models   *EvaluationModelSource
	mu       sync.Mutex
	seeds    map[string]seedState
	runs     map[string]bool
}

func New(root string, adapters map[string]Adapter) (*Driver, error) {
	return NewWithModelSource(root, adapters, NewSimulatedEvaluationModelSource())
}

func NewWithModelSource(root string, adapters map[string]Adapter, models *EvaluationModelSource) (*Driver, error) {
	root = strings.TrimSpace(root)
	if root == "" || len(adapters) == 0 || models == nil {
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
	return &Driver{root: root, adapters: copyAdapters, models: models, seeds: map[string]seedState{}, runs: map[string]bool{}}, nil
}

func NewCore(root string, adapters map[string]Adapter) (*Driver, error) {
	return NewCoreWithModelSource(root, adapters, NewSimulatedEvaluationModelSource())
}

func NewCoreWithModelSource(root string, adapters map[string]Adapter, models *EvaluationModelSource) (*Driver, error) {
	for _, category := range agenteval.CoreCategories {
		if adapters[category] == nil {
			return nil, fmt.Errorf("core SQLite evaluation adapter %s is required", category)
		}
	}
	return NewWithModelSource(root, adapters, models)
}

// NewCoreDriver assembles the complete seven-category development corpus from
// production workflow adapters. Keeping assembly here prevents callers from
// accidentally running a partial registry while believing it is a V01 core
// evaluation.
func NewCoreDriver(root string, authority agentsdk.ConversationAuthority) (*Driver, error) {
	return NewCoreDriverWithModelSource(root, authority, NewSimulatedEvaluationModelSource())
}

func NewCoreDriverWithModelSource(root string, authority agentsdk.ConversationAuthority, models *EvaluationModelSource) (*Driver, error) {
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
	return NewCoreWithModelSource(root, adapters, models)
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
		seed, err = driver.createSeed(ctx, caseKey, adapter, SeedRequest{SuiteID: request.SuiteID, Split: request.Split, Repeat: request.Repeat, Arm: request.Arm, Case: request.Case})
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
	environment.Models = driver.models
	result, runErr := adapter.Run(ctx, environment, request, append(json.RawMessage(nil), seed.payload...))
	closeErr := closeEnvironment()
	if runErr != nil || closeErr != nil {
		return agenteval.DriverResult{}, errors.Join(runErr, closeErr)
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
	environment.Models = driver.models
	snapshot, seedErr := adapter.Seed(ctx, environment, request)
	if seedErr == nil {
		seedErr = snapshot.Validate()
	}
	if seedErr == nil {
		_, seedErr = environment.Database.ExecContext(ctx, "PRAGMA journal_mode=DELETE")
	}
	closeErr := closeEnvironment()
	if seedErr != nil || closeErr != nil {
		return seedState{}, errors.Join(seedErr, closeErr)
	}
	return seedState{databasePath: databasePath, artifactPath: artifactPath, payload: append(json.RawMessage(nil), snapshot.RuntimeState...)}, nil
}

func openEnvironment(ctx context.Context, databasePath, artifactPath string, initialize bool) (*Environment, func() error, error) {
	database, err := sql.Open("sqlite", databasePath)
	if err != nil {
		return nil, nil, err
	}
	database.SetMaxOpenConns(1)
	fail := func(cause error) (*Environment, func() error, error) {
		return nil, nil, errors.Join(cause, database.Close())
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
		return fail(errors.Join(err, content.Close()))
	}
	repository := agentstore.NewConversationStore(store)
	projectors, err := agentstore.ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		return fail(errors.Join(fmt.Errorf("compile evaluation Conversation Harness projectors: %w", err), content.Close()))
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		return fail(errors.Join(fmt.Errorf("bind evaluation Conversation Harness projectors: %w", err), content.Close()))
	}
	var once sync.Once
	var closeErr error
	closeEnvironment := func() error {
		once.Do(func() {
			closeErr = errors.Join(content.Close(), database.Close())
		})
		return closeErr
	}
	return &Environment{Database: database, Repository: repository, ArtifactContent: content, DatabasePath: databasePath, ArtifactPath: artifactPath}, closeEnvironment, nil
}

func stablePathKey(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:16])
}

func copyFile(source, target string) (returnErr error) {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open SQLite evaluation seed: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, input.Close()) }()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create SQLite evaluation arm: %w", err)
	}
	outputOpen := true
	defer func() {
		if outputOpen {
			returnErr = errors.Join(returnErr, output.Close())
		}
	}()
	if _, err = io.Copy(output, input); err != nil {
		return fmt.Errorf("copy SQLite evaluation arm: %w", err)
	}
	if err = output.Sync(); err != nil {
		return fmt.Errorf("sync SQLite evaluation arm: %w", err)
	}
	if err = output.Close(); err != nil {
		outputOpen = false
		return fmt.Errorf("close SQLite evaluation arm: %w", err)
	}
	outputOpen = false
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
