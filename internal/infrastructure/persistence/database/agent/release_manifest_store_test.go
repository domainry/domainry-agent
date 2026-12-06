package agent

import (
	"strings"
	"testing"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	"github.com/domainry/domainry-orm/query"
)

func TestReleaseManifestStorePersistsPhysicalEvidenceAndReverseLookups(t *testing.T) {
	store, database := openAgentStore(t)
	releases := NewReleaseManifestStore(store)
	manifest := releaseManifestFixture(t, "release-one", "one")
	quality := releaseQualityFixture(t, manifest, true)
	if err := releases.RegisterEvaluated(t.Context(), manifest, quality); err != nil {
		t.Fatal(err)
	}
	if err := releases.RegisterEvaluated(t.Context(), manifest, quality); err != nil {
		t.Fatalf("idempotent registration: %v", err)
	}
	resolvedQuality, found, err := releases.ResolveQuality(t.Context(), manifest.Digest())
	if err != nil || !found || resolvedQuality.Digest() != quality.Digest() || !resolvedQuality.Passed() {
		t.Fatalf("quality=%+v found=%t err=%v", resolvedQuality, found, err)
	}
	for name, resolve := range map[string]func() (releasegovernance.Manifest, bool, error){
		"release": func() (releasegovernance.Manifest, bool, error) {
			return releases.ResolveRelease(t.Context(), manifest.Digest())
		},
		"HarnessSpec": func() (releasegovernance.Manifest, bool, error) {
			return releases.ResolveHarnessSpec(t.Context(), manifest.Spec().HarnessSpecDigest)
		},
		"evaluation": func() (releasegovernance.Manifest, bool, error) {
			return releases.ResolveEvaluationReport(t.Context(), manifest.Spec().EvaluationReports.Holdout)
		},
	} {
		resolved, found, err := resolve()
		if err != nil || !found || resolved.Digest() != manifest.Digest() {
			t.Fatalf("%s resolved=%s found=%t err=%v", name, resolved.Digest(), found, err)
		}
	}
	var manifestJSONColumns int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pragma_table_info('_agent_release_manifests') WHERE name LIKE '%json%'`).Scan(&manifestJSONColumns); err != nil {
		t.Fatal(err)
	}
	if manifestJSONColumns != 0 {
		t.Fatalf("Release Manifest leaked into %d JSON column(s)", manifestJSONColumns)
	}
	var qualityJSONColumns int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pragma_table_info('_agent_release_quality_attestations') WHERE name LIKE '%json%'`).Scan(&qualityJSONColumns); err != nil {
		t.Fatal(err)
	}
	if qualityJSONColumns != 0 {
		t.Fatalf("Release quality leaked into %d JSON column(s)", qualityJSONColumns)
	}
}

func TestReleaseManifestStorePersistsChangeIdentityOnPostgreSQL(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	releases := NewReleaseManifestStore(fixture.store)
	manifest := releaseManifestFixture(t, "release-postgres-identity", "postgres-identity")
	quality := releaseQualityFixture(t, manifest, true)
	if err := releases.RegisterEvaluated(t.Context(), manifest, quality); err != nil {
		t.Fatal(err)
	}
	resolved, found, err := releases.ResolveRelease(t.Context(), manifest.Digest())
	if err != nil || !found || resolved.Digest() != manifest.Digest() {
		t.Fatalf("resolved=%s found=%t err=%v", resolved.Digest(), found, err)
	}
	statement, args, err := query.NewSelectBuilder(fixture.store.Renderer(), agentReleaseManifestTable).
		Columns("context_memory_digest", "changed_components", "evidence_index_digest").
		Where(query.Equal("release_digest", manifest.Digest())).Build()
	if err != nil {
		t.Fatal(err)
	}
	var contextMemoryDigest, changedComponents, evidenceIndexDigest string
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(), statement, args...).Scan(&contextMemoryDigest, &changedComponents, &evidenceIndexDigest); err != nil {
		t.Fatal(err)
	}
	spec := manifest.Spec()
	if contextMemoryDigest != spec.ContextMemoryDigest || changedComponents != strings.Join(spec.ChangedComponents, ",") || evidenceIndexDigest != spec.EvidenceIndexDigest {
		t.Fatalf("physical release identity context=%q components=%q evidence_index=%q", contextMemoryDigest, changedComponents, evidenceIndexDigest)
	}
}

func TestReleaseManifestStoreRejectsAmbiguousReportOwnershipAtomically(t *testing.T) {
	store, _ := openAgentStore(t)
	releases := NewReleaseManifestStore(store)
	first := releaseManifestFixture(t, "release-one", "one")
	if err := releases.RegisterEvaluated(t.Context(), first, releaseQualityFixture(t, first, true)); err != nil {
		t.Fatal(err)
	}
	secondSpec := releaseManifestSpec("release-two", "two")
	secondSpec.EvaluationReports.Gate = first.Spec().EvaluationReports.Gate
	second, err := releasegovernance.NewManifest(secondSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err = releases.RegisterEvaluated(t.Context(), second, releaseQualityFixture(t, second, true)); err == nil || !strings.Contains(err.Error(), "evaluation report bindings") {
		t.Fatalf("ambiguous report registration error=%v", err)
	}
	if _, found, err := releases.ResolveRelease(t.Context(), second.Digest()); err != nil || found {
		t.Fatalf("partial Manifest survived rolled-back report conflict: found=%t err=%v", found, err)
	}
	if _, found, err := releases.ResolveQuality(t.Context(), second.Digest()); err != nil || found {
		t.Fatalf("partial quality attestation survived rolled-back report conflict: found=%t err=%v", found, err)
	}
}

func TestRunAndEffectReverseTraceImmutableReleaseManifest(t *testing.T) {
	store, database := openAgentStore(t)
	releases := NewReleaseManifestStore(store)
	manifest := releaseManifestFixture(t, "release-trace", "trace")
	if err := releases.Register(t.Context(), manifest); err != nil {
		t.Fatal(err)
	}
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Now().UTC().Truncate(time.Millisecond)
	run := agentmodel.AgentTaskRun{
		ID: "release-trace-run", TenantID: "release-trace-tenant", TaskKey: "review", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "release-trace-run", MaxAttempts: 1,
		CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	envelope := releaseRunEnvelopeFixture(t, run.ID, harness.Digest(manifest.Digest()))
	if _, replay, err := repository.CreateTaskRun(t.Context(), run, envelope); err != nil || replay {
		t.Fatalf("create trace Run replay=%t err=%v", replay, err)
	}
	resolved, found, err := releases.ResolveRun(t.Context(), "task", run.TenantID, run.ID)
	if err != nil || !found || resolved.Digest() != manifest.Digest() {
		t.Fatalf("Run release resolved=%s found=%t err=%v", resolved.Digest(), found, err)
	}
	effectID := "effect-release-trace"
	insert, args, err := query.NewInsertBuilder(store.Renderer(), harnessRunEffectTable).Columns(
		"run_namespace", "scope_key", "run_id", "effect_id", "idempotency_key", "effect_kind", "handler_key", "handler_version",
		"effect_mutability", "resource_pool", "resource_class", "execution_timeout_ms", "max_input_bytes", "max_authorization_bytes", "max_plan_bytes", "max_result_bytes",
		"filesystem_policy", "network_policy", "attempt_number", "status", "input_json", "input_bytes", "descriptor_digest",
		"authorization_json", "authorization_contract", "authorization_version", "authorization_digest", "authorization_bytes", "plan_json", "plan_bytes",
		"prepared_at", "revision", "updated_at",
	).Values(
		"task", run.TenantID, run.ID, effectID, "release-trace-effect-key", "tool", "test-handler", "1",
		"read", "tool", "test", int64(1_000), int64(1_024), int64(1_024), int64(1_024), int64(1_024),
		"none", "deny", int64(1), "prepared", []byte(`{}`), int64(2), string(harness.NewDigest([]byte("descriptor"))),
		[]byte(`{}`), "test.authorization", int64(1), string(harness.NewDigest([]byte(`{}`))), int64(2), []byte(`{}`), int64(2),
		now.UnixMilli(), int64(1), now.UnixMilli(),
	).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), insert, args...); err != nil {
		t.Fatal(err)
	}
	resolved, found, err = releases.ResolveEffect(t.Context(), "task", run.TenantID, run.ID, effectID)
	if err != nil || !found || resolved.Digest() != manifest.Digest() {
		t.Fatalf("Effect release resolved=%s found=%t err=%v", resolved.Digest(), found, err)
	}
}

func releaseManifestFixture(t *testing.T, version, salt string) releasegovernance.Manifest {
	t.Helper()
	manifest, err := releasegovernance.NewManifest(releaseManifestSpec(version, salt))
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func releaseQualityFixture(t *testing.T, manifest releasegovernance.Manifest, passed bool) releasegovernance.ReleaseQualityAttestation {
	t.Helper()
	attestation, err := releasegovernance.NewReleaseQualityAttestation(manifest, releasegovernance.ReleaseQualitySpec{
		Version: releasegovernance.ReleaseQualityAttestationVersion, ReleaseDigest: manifest.Digest(), EvaluationReports: manifest.Spec().EvaluationReports,
		ModelFamilies: 2, ProviderCachePassed: passed, MemoryPassed: passed, CompactionPassed: passed, OverallPassed: passed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return attestation
}

func releaseManifestSpec(version, salt string) releasegovernance.ManifestSpec {
	digest := func(kind string) string { return string(harness.NewDigest([]byte(kind + ":" + salt))) }
	return releasegovernance.ManifestSpec{
		Version: version, AgentBinaryCommit: "commit-" + salt, AgentBinaryDigest: digest("binary"), AgentSourceDigest: digest("source"), BuildProvenanceDigest: digest("provenance"),
		HarnessVersion: "harness-v1", SDKVersion: "sdk-v1", SchemaDigest: digest("schema"), HarnessSpecDigest: digest("spec"),
		ModelConfigDigest: digest("model"), PromptDigest: digest("prompt"), ToolCatalogDigest: digest("tools"), PolicyDigest: digest("policy"), ContextMemoryDigest: digest("context-memory"), ChangedComponents: []string{"model"}, TaskSetDigest: digest("tasks"),
		PriceTableDigest: digest("prices"), ModelTapeDigest: digest("tape"), EvidenceIndexDigest: digest("evidence-index"), EvaluationReports: releasegovernance.EvaluationReports{
			Development: digest("development"), Holdout: digest("holdout"), Gate: digest("gate"),
			ProviderCacheDevelopment: digest("cache-development"), ProviderCacheHoldout: digest("cache-holdout"),
			MemoryDevelopment: digest("memory-development"), MemoryHoldout: digest("memory-holdout"),
			CompactionDevelopment: digest("compaction-development"), CompactionHoldout: digest("compaction-holdout"),
		},
	}
}

func releaseRunEnvelopeFixture(t *testing.T, runID string, releaseDigest harness.Digest) harness.RunEnvelope {
	t.Helper()
	input, err := harness.FreezeInputSnapshot("release.trace.input", 1, map[string]any{"run_id": runID})
	if err != nil {
		t.Fatal(err)
	}
	reference := func(key string) harness.SnapshotRef {
		return harness.SnapshotRef{Key: key, Version: "1", Digest: harness.NewDigest([]byte(key))}
	}
	spec, err := harness.NewHarnessSpecSnapshotForRelease(reference("agent"), reference("model"), reference("tools"), harness.DisabledMemoryPolicy(), harnessStoreTestHandlerDigest(), releaseDigest)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := harness.NewRunPolicySnapshot("release-policy", struct{}{}, harness.DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := harness.NewRunEnvelope(harness.RunID(runID), harness.RunModeTask, input, spec, policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}
