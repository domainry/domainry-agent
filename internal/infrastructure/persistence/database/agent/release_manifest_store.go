package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	"github.com/domainry/domainry-orm/query"
)

var releaseManifestColumns = []string{
	"release_digest", "version", "agent_binary_commit", "agent_binary_digest", "agent_source_digest", "build_provenance_digest", "harness_version", "sdk_version",
	"schema_digest", "harness_spec_digest", "model_config_digest", "prompt_digest", "tool_catalog_digest",
	"policy_digest", "context_memory_digest", "changed_components", "task_set_digest", "price_table_digest", "model_tape_digest", "evidence_index_digest", "development_report_digest",
	"holdout_report_digest", "gate_report_digest", "provider_cache_development_digest", "provider_cache_holdout_digest",
	"memory_development_digest", "memory_holdout_digest", "compaction_development_digest", "compaction_holdout_digest", "registered_at",
}

var releaseQualityColumns = []string{
	"attestation_digest", "release_digest", "development_report_digest", "holdout_report_digest", "gate_report_digest",
	"provider_cache_development_digest", "provider_cache_holdout_digest", "memory_development_digest", "memory_holdout_digest",
	"compaction_development_digest", "compaction_holdout_digest", "model_families", "provider_cache_passed", "memory_passed",
	"compaction_passed", "overall_passed", "verified_at",
}

// ReleaseManifestStore persists immutable release evidence without a JSON
// payload. Every identity used by rollback, Run recovery or evaluation reverse
// lookup remains a directly queryable physical column.
type ReleaseManifestStore struct{ store *Store }

func NewReleaseManifestStore(store *Store) *ReleaseManifestStore {
	return &ReleaseManifestStore{store: store}
}

func (s *ReleaseManifestStore) Register(ctx context.Context, manifest releasegovernance.Manifest) error {
	return s.register(ctx, manifest, nil)
}

// RegisterEvaluated atomically persists a Manifest, all report reverse
// bindings, and the derived quality attestation. The database boundary stays
// set based: nine report bindings are inserted in one statement.
func (s *ReleaseManifestStore) RegisterEvaluated(ctx context.Context, manifest releasegovernance.Manifest, attestation releasegovernance.ReleaseQualityAttestation) error {
	if !attestation.ValidFor(manifest) {
		return fmt.Errorf("evaluated Release Manifest registration has an invalid quality attestation")
	}
	return s.register(ctx, manifest, &attestation)
}

func (s *ReleaseManifestStore) register(ctx context.Context, manifest releasegovernance.Manifest, attestation *releasegovernance.ReleaseQualityAttestation) error {
	if s == nil || s.store == nil || s.store.Database() == nil || ctx == nil || !manifest.Valid() {
		return fmt.Errorf("Release Manifest registration is invalid")
	}
	spec := manifest.Spec()
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return fmt.Errorf("begin Release Manifest registration: %w", err)
	}
	insert, args, err := query.NewInsertBuilder(s.store.Renderer(), agentReleaseManifestTable).
		Columns(releaseManifestColumns...).
		Values(
			manifest.Digest(), spec.Version, spec.AgentBinaryCommit, spec.AgentBinaryDigest, spec.AgentSourceDigest, spec.BuildProvenanceDigest, spec.HarnessVersion, spec.SDKVersion,
			spec.SchemaDigest, spec.HarnessSpecDigest, spec.ModelConfigDigest, spec.PromptDigest, spec.ToolCatalogDigest,
			spec.PolicyDigest, spec.ContextMemoryDigest, strings.Join(spec.ChangedComponents, ","), spec.TaskSetDigest, spec.PriceTableDigest, spec.ModelTapeDigest, spec.EvidenceIndexDigest, spec.EvaluationReports.Development,
			spec.EvaluationReports.Holdout, spec.EvaluationReports.Gate,
			spec.EvaluationReports.ProviderCacheDevelopment, spec.EvaluationReports.ProviderCacheHoldout,
			spec.EvaluationReports.MemoryDevelopment, spec.EvaluationReports.MemoryHoldout,
			spec.EvaluationReports.CompactionDevelopment, spec.EvaluationReports.CompactionHoldout,
			time.Now().UTC().UnixMilli(),
		).Build()
	if err != nil {
		return errors.Join(fmt.Errorf("build Release Manifest registration: %w", err), rollbackReleaseManifest(tx))
	}
	if _, err = tx.ExecContext(ctx, insert, args...); err != nil {
		registrationErr := errors.Join(fmt.Errorf("insert immutable Release Manifest: %w", err), rollbackReleaseManifest(tx))
		existing, found, loadErr := s.ResolveRelease(ctx, manifest.Digest())
		if loadErr == nil && found && existing.Digest() == manifest.Digest() {
			if attestation == nil {
				return nil
			}
			quality, qualityFound, qualityErr := s.ResolveQuality(ctx, manifest.Digest())
			if qualityErr != nil {
				return errors.Join(registrationErr, fmt.Errorf("resolve existing Release quality attestation: %w", qualityErr))
			}
			if qualityFound && quality.Digest() == attestation.Digest() {
				return nil
			}
			if qualityFound {
				return errors.Join(registrationErr, fmt.Errorf("Release quality attestation conflicts with immutable release %s", manifest.Digest()))
			}
			return s.registerQuality(ctx, manifest, *attestation)
		}
		return errors.Join(registrationErr, wrapReleaseManifestError("resolve conflicting Release Manifest", loadErr))
	}
	reportInsert := query.NewInsertBuilder(s.store.Renderer(), agentReleaseReportTable).
		Columns("report_digest", "release_digest", "stage")
	for _, reference := range spec.EvaluationReports.References() {
		reportInsert.Values(reference.Digest, manifest.Digest(), reference.Stage)
	}
	statement, reportArgs, err := reportInsert.Build()
	if err != nil {
		return errors.Join(fmt.Errorf("build evaluation report bindings: %w", err), rollbackReleaseManifest(tx))
	}
	if _, err = tx.ExecContext(ctx, statement, reportArgs...); err != nil {
		return errors.Join(fmt.Errorf("insert evaluation report bindings as one batch: %w", err), rollbackReleaseManifest(tx))
	}
	if attestation != nil {
		if err = s.insertReleaseQuality(ctx, tx, *attestation); err != nil {
			return errors.Join(err, rollbackReleaseManifest(tx))
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit Release Manifest registration: %w", err)
	}
	return nil
}

func (s *ReleaseManifestStore) registerQuality(ctx context.Context, manifest releasegovernance.Manifest, attestation releasegovernance.ReleaseQualityAttestation) error {
	if !attestation.ValidFor(manifest) {
		return fmt.Errorf("Release quality registration is invalid")
	}
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return fmt.Errorf("begin Release quality registration: %w", err)
	}
	if err = s.insertReleaseQuality(ctx, tx, attestation); err != nil {
		registrationErr := errors.Join(err, rollbackReleaseManifest(tx))
		existing, found, resolveErr := s.ResolveQuality(ctx, manifest.Digest())
		if resolveErr == nil && found && existing.Digest() == attestation.Digest() {
			return nil
		}
		return errors.Join(registrationErr, wrapReleaseManifestError("resolve concurrent Release quality registration", resolveErr))
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit Release quality registration: %w", err)
	}
	return nil
}

func (s *ReleaseManifestStore) insertReleaseQuality(ctx context.Context, tx *sql.Tx, attestation releasegovernance.ReleaseQualityAttestation) error {
	spec := attestation.Spec()
	reports := spec.EvaluationReports
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), agentReleaseQualityTable).
		Columns(releaseQualityColumns...).
		Values(
			attestation.Digest(), spec.ReleaseDigest, reports.Development, reports.Holdout, reports.Gate,
			reports.ProviderCacheDevelopment, reports.ProviderCacheHoldout, reports.MemoryDevelopment, reports.MemoryHoldout,
			reports.CompactionDevelopment, reports.CompactionHoldout, int64(spec.ModelFamilies), spec.ProviderCachePassed,
			spec.MemoryPassed, spec.CompactionPassed, spec.OverallPassed, time.Now().UTC().UnixMilli(),
		).Build()
	if err != nil {
		return fmt.Errorf("build Release quality registration: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("insert immutable Release quality attestation: %w", err)
	}
	return nil
}

func rollbackReleaseManifest(tx *sql.Tx) error {
	if tx == nil {
		return nil
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("rollback Release Manifest registration: %w", err)
	}
	return nil
}

func wrapReleaseManifestError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func (s *ReleaseManifestStore) ResolveRelease(ctx context.Context, digest string) (releasegovernance.Manifest, bool, error) {
	return s.resolveManifest(ctx, query.Equal("release_digest", strings.TrimSpace(digest)))
}

func (s *ReleaseManifestStore) ResolveHarnessSpec(ctx context.Context, digest string) (releasegovernance.Manifest, bool, error) {
	return s.resolveManifest(ctx, query.Equal("harness_spec_digest", strings.TrimSpace(digest)))
}

func (s *ReleaseManifestStore) ResolveEvaluationReport(ctx context.Context, digest string) (releasegovernance.Manifest, bool, error) {
	if err := s.valid(); err != nil || ctx == nil || !harness.Digest(strings.TrimSpace(digest)).Valid() {
		return releasegovernance.Manifest{}, false, errors.Join(fmt.Errorf("evaluation report lookup is invalid"), err)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentReleaseReportTable).
		Columns("release_digest").Where(query.Equal("report_digest", strings.TrimSpace(digest))).Limit(1).Build()
	if err != nil {
		return releasegovernance.Manifest{}, false, fmt.Errorf("build evaluation report release lookup: %w", err)
	}
	var releaseDigest string
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&releaseDigest); errors.Is(err, sql.ErrNoRows) {
		return releasegovernance.Manifest{}, false, nil
	} else if err != nil {
		return releasegovernance.Manifest{}, false, fmt.Errorf("resolve evaluation report release: %w", err)
	}
	return s.ResolveRelease(ctx, releaseDigest)
}

func (s *ReleaseManifestStore) ResolveQuality(ctx context.Context, releaseDigest string) (releasegovernance.ReleaseQualityAttestation, bool, error) {
	if err := s.valid(); err != nil || ctx == nil || !harness.Digest(strings.TrimSpace(releaseDigest)).Valid() {
		return releasegovernance.ReleaseQualityAttestation{}, false, errors.Join(fmt.Errorf("Release quality lookup is invalid"), err)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentReleaseQualityTable).
		Columns(releaseQualityColumns[:len(releaseQualityColumns)-1]...).Where(query.Equal("release_digest", strings.TrimSpace(releaseDigest))).Limit(1).Build()
	if err != nil {
		return releasegovernance.ReleaseQualityAttestation{}, false, fmt.Errorf("build Release quality lookup: %w", err)
	}
	var digest, storedRelease string
	var modelFamilies int64
	var spec releasegovernance.ReleaseQualitySpec
	reports := &spec.EvaluationReports
	err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(
		&digest, &storedRelease, &reports.Development, &reports.Holdout, &reports.Gate,
		&reports.ProviderCacheDevelopment, &reports.ProviderCacheHoldout, &reports.MemoryDevelopment, &reports.MemoryHoldout,
		&reports.CompactionDevelopment, &reports.CompactionHoldout, &modelFamilies, &spec.ProviderCachePassed,
		&spec.MemoryPassed, &spec.CompactionPassed, &spec.OverallPassed,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return releasegovernance.ReleaseQualityAttestation{}, false, nil
	}
	if err != nil {
		return releasegovernance.ReleaseQualityAttestation{}, false, fmt.Errorf("scan Release quality attestation: %w", err)
	}
	if modelFamilies < 1 || modelFamilies > int64(^uint(0)>>1) {
		return releasegovernance.ReleaseQualityAttestation{}, false, fmt.Errorf("stored Release quality model-family count is invalid")
	}
	manifest, found, err := s.ResolveRelease(ctx, storedRelease)
	if err != nil {
		return releasegovernance.ReleaseQualityAttestation{}, false, fmt.Errorf("resolve Release quality Manifest: %w", err)
	}
	if !found {
		return releasegovernance.ReleaseQualityAttestation{}, false, fmt.Errorf("stored Release quality Manifest is missing")
	}
	spec.Version = releasegovernance.ReleaseQualityAttestationVersion
	spec.ReleaseDigest = storedRelease
	spec.ModelFamilies = int(modelFamilies)
	attestation, err := releasegovernance.NewReleaseQualityAttestation(manifest, spec)
	if err != nil || attestation.Digest() != digest {
		return releasegovernance.ReleaseQualityAttestation{}, false, errors.Join(fmt.Errorf("stored Release quality physical projection drift"), err)
	}
	return attestation, true, nil
}

func (s *ReleaseManifestStore) ResolveRun(ctx context.Context, runKind, scopeKey, runID string) (releasegovernance.Manifest, bool, error) {
	if err := s.valid(); err != nil || ctx == nil || strings.TrimSpace(runKind) == "" || strings.TrimSpace(scopeKey) == "" || strings.TrimSpace(runID) == "" {
		return releasegovernance.Manifest{}, false, errors.Join(fmt.Errorf("Run release lookup is invalid"), err)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns("harness_release_digest").
		Where(query.And(query.Equal("run_kind", runKind), query.Equal("scope_key", scopeKey), query.Equal("run_id", runID))).Limit(1).Build()
	if err != nil {
		return releasegovernance.Manifest{}, false, fmt.Errorf("build Run release lookup: %w", err)
	}
	var digest sql.NullString
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&digest); errors.Is(err, sql.ErrNoRows) {
		return releasegovernance.Manifest{}, false, nil
	} else if err != nil {
		return releasegovernance.Manifest{}, false, fmt.Errorf("resolve Run release digest: %w", err)
	}
	if !digest.Valid || !harness.Digest(digest.String).Valid() {
		return releasegovernance.Manifest{}, false, fmt.Errorf("Run has no valid physical Release Manifest digest")
	}
	return s.ResolveRelease(ctx, digest.String)
}

func (s *ReleaseManifestStore) ResolveEffect(ctx context.Context, namespace, scopeKey, runID, effectID string) (releasegovernance.Manifest, bool, error) {
	if err := s.valid(); err != nil || ctx == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(scopeKey) == "" || strings.TrimSpace(runID) == "" || strings.TrimSpace(effectID) == "" {
		return releasegovernance.Manifest{}, false, errors.Join(fmt.Errorf("Effect release lookup is invalid"), err)
	}
	renderer := s.store.Renderer()
	effectAlias, runAlias := renderer.Identifier("effect"), renderer.Identifier("run")
	qualified := func(alias, column string) string { return alias + "." + renderer.Identifier(column) }
	statement := "SELECT " + qualified(runAlias, "harness_release_digest") +
		" FROM " + renderer.Table(harnessRunEffectTable) + " AS " + effectAlias +
		" INNER JOIN " + renderer.Table(agentRunTable) + " AS " + runAlias + " ON " +
		qualified(runAlias, "run_kind") + " = " + qualified(effectAlias, "run_namespace") + " AND " +
		qualified(runAlias, "scope_key") + " = " + qualified(effectAlias, "scope_key") + " AND " +
		qualified(runAlias, "run_id") + " = " + qualified(effectAlias, "run_id") +
		" WHERE " + qualified(effectAlias, "run_namespace") + " = " + renderer.Placeholder(1) + " AND " +
		qualified(effectAlias, "scope_key") + " = " + renderer.Placeholder(2) + " AND " +
		qualified(effectAlias, "run_id") + " = " + renderer.Placeholder(3) + " AND " +
		qualified(effectAlias, "effect_id") + " = " + renderer.Placeholder(4) + " LIMIT 1"
	var digest sql.NullString
	if err := s.store.Database().QueryRowContext(ctx, statement, namespace, scopeKey, runID, effectID).Scan(&digest); errors.Is(err, sql.ErrNoRows) {
		return releasegovernance.Manifest{}, false, nil
	} else if err != nil {
		return releasegovernance.Manifest{}, false, fmt.Errorf("resolve Effect release digest: %w", err)
	}
	if !digest.Valid || !harness.Digest(digest.String).Valid() {
		return releasegovernance.Manifest{}, false, fmt.Errorf("Effect owner Run has no valid physical Release Manifest digest")
	}
	return s.ResolveRelease(ctx, digest.String)
}

func (s *ReleaseManifestStore) resolveManifest(ctx context.Context, predicate query.Predicate) (releasegovernance.Manifest, bool, error) {
	if err := s.valid(); err != nil || ctx == nil || predicate == nil {
		return releasegovernance.Manifest{}, false, errors.Join(fmt.Errorf("Release Manifest lookup is invalid"), err)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentReleaseManifestTable).
		Columns(releaseManifestColumns[:len(releaseManifestColumns)-1]...).Where(predicate).Limit(1).Build()
	if err != nil {
		return releasegovernance.Manifest{}, false, fmt.Errorf("build Release Manifest lookup: %w", err)
	}
	var digest string
	var changedComponents string
	var spec releasegovernance.ManifestSpec
	err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(
		&digest, &spec.Version, &spec.AgentBinaryCommit, &spec.AgentBinaryDigest, &spec.AgentSourceDigest, &spec.BuildProvenanceDigest, &spec.HarnessVersion, &spec.SDKVersion,
		&spec.SchemaDigest, &spec.HarnessSpecDigest, &spec.ModelConfigDigest, &spec.PromptDigest, &spec.ToolCatalogDigest,
		&spec.PolicyDigest, &spec.ContextMemoryDigest, &changedComponents, &spec.TaskSetDigest, &spec.PriceTableDigest, &spec.ModelTapeDigest, &spec.EvidenceIndexDigest, &spec.EvaluationReports.Development,
		&spec.EvaluationReports.Holdout, &spec.EvaluationReports.Gate,
		&spec.EvaluationReports.ProviderCacheDevelopment, &spec.EvaluationReports.ProviderCacheHoldout,
		&spec.EvaluationReports.MemoryDevelopment, &spec.EvaluationReports.MemoryHoldout,
		&spec.EvaluationReports.CompactionDevelopment, &spec.EvaluationReports.CompactionHoldout,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return releasegovernance.Manifest{}, false, nil
	}
	if err != nil {
		return releasegovernance.Manifest{}, false, fmt.Errorf("scan Release Manifest: %w", err)
	}
	spec.ChangedComponents = strings.Split(changedComponents, ",")
	manifest, err := releasegovernance.NewManifest(spec)
	if err != nil || manifest.Digest() != digest {
		return releasegovernance.Manifest{}, false, errors.Join(fmt.Errorf("stored Release Manifest physical projection drift"), err)
	}
	return manifest, true, nil
}

func (s *ReleaseManifestStore) valid() error {
	if s == nil || s.store == nil || s.store.Database() == nil || s.store.Renderer() == nil {
		return fmt.Errorf("Release Manifest store is unavailable")
	}
	return nil
}
