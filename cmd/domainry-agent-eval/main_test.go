package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	modeladapter "github.com/domainry/domainry-agent/internal/adapters/model"
	"github.com/domainry/domainry-agent/internal/agenteval"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releaseartifact"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

func TestRunProviderCacheExperimentValidatesImmutableOutputAndStrictInput(t *testing.T) {
	if _, err := runProviderCacheExperiment(context.Background(), "missing.json", ""); err == nil || !strings.Contains(err.Error(), "-provider-cache-output is required") {
		t.Fatalf("missing immutable output was accepted: %v", err)
	}
	input := filepath.Join(t.TempDir(), "provider-cache.json")
	if err := os.WriteFile(input, []byte(`{"suite":{},"price_table":{},"experiment":{},"unknown":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runProviderCacheExperiment(context.Background(), input, filepath.Join(t.TempDir(), "evidence.json")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("non-strict Provider Cache input was accepted: %v", err)
	}
}

func TestBuildCompactionEvidenceValidatesImmutableOutputAndStrictInput(t *testing.T) {
	if _, err := buildCompactionEvidence("missing.json", ""); err == nil || !strings.Contains(err.Error(), "-compaction-output is required") {
		t.Fatalf("missing immutable Compaction output was accepted: %v", err)
	}
	input := filepath.Join(t.TempDir(), "compaction.json")
	if err := os.WriteFile(input, []byte(`{"suite":{},"verifier_sha256":"","endpoint_sha256":"","runtime":[],"assessments":[],"unknown":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildCompactionEvidence(input, filepath.Join(t.TempDir(), "evidence.json")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("non-strict Compaction input was accepted: %v", err)
	}
}

func TestBuildModelQualityEvidenceValidatesImmutableOutputAndStrictInput(t *testing.T) {
	if _, err := buildModelQualityEvidence("missing.json", ""); err == nil || !strings.Contains(err.Error(), "-model-quality-output is required") {
		t.Fatalf("missing immutable Model Quality output was accepted: %v", err)
	}
	input := filepath.Join(t.TempDir(), "model-quality.json")
	if err := os.WriteFile(input, []byte(`{"suite":{},"provider_calls":[],"verifier_sha256":"","observations":[],"unknown":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildModelQualityEvidence(input, filepath.Join(t.TempDir(), "evidence.json")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("non-strict Model Quality input was accepted: %v", err)
	}
}

func TestScoreReleaseRequiresImmutableOutput(t *testing.T) {
	if _, err := scoreRelease("missing.json", ""); err == nil || !strings.Contains(err.Error(), "-release-output is required") {
		t.Fatalf("missing immutable Continuous Gate output was accepted: %v", err)
	}
}

func TestWriteNewJSONCreatesImmutableOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "suite.json")
	want := map[string]any{"suite": "v01", "cases": float64(7)}
	if err := writeNewJSON(path, want); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err = json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["suite"] != want["suite"] || got["cases"] != want["cases"] {
		t.Fatalf("got=%v", got)
	}
	if err = writeNewJSON(path, map[string]any{"suite": "overwritten"}); err == nil {
		t.Fatal("immutable output was overwritten")
	}
	rawAfter, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawAfter) != string(raw) {
		t.Fatal("immutable output changed after rejected overwrite")
	}
}

func TestPrepareNewJSONOutputsCreatesParentsAndRejectsInvalidTargets(t *testing.T) {
	directory := t.TempDir()
	first := filepath.Join(directory, "evidence", "suite.json")
	second := filepath.Join(directory, "evidence", "report.json")
	if err := prepareNewJSONOutputs(first, second, ""); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Dir(first))
	if err != nil || !info.IsDir() {
		t.Fatalf("output parent info=%v err=%v", info, err)
	}
	if err = os.WriteFile(first, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = prepareNewJSONOutputs(first, second); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing immutable output err=%v", err)
	}
	third := filepath.Join(directory, "other", "third.json")
	if err = prepareNewJSONOutputs(third, third); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("duplicate immutable output err=%v", err)
	}
}

func TestPersistFailedCoreRunWritesFailureMarkerBeforePrimaryEvidence(t *testing.T) {
	directory := t.TempDir()
	stabilityPath := filepath.Join(directory, "model-stability.json")
	suitePath := filepath.Join(directory, "suite.json")
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "failure-source-commit", BaselineConfigVersion: "baseline-v1", DomainryConfigVersion: "domainry-v1",
		Model:  agenteval.Model{Provider: "gateway", Protocol: "chat_completions", Model: "failure-model", Fingerprint: "failure-model-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 128_000, MaxOutputTokens: 32_000, TimeoutMillis: 180_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := agenteval.NewModelStabilityPlanIdentity(plan)
	if err != nil {
		t.Fatal(err)
	}
	err = persistFailedCoreRun(
		agenteval.ModelStabilityExecution{PlanIdentity: identity}, 5,
		suitePath, filepath.Join(directory, "report.json"), filepath.Join(directory, "provider.json"), stabilityPath, filepath.Join(directory, "failure-distribution.json"),
		&agenteval.ModelStabilityRunError{Repeat: 1, Stage: "execution", Err: errors.New("injected failure")},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(suitePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("suite should not exist without a completed primary repeat: %v", err)
	}
	var failure agenteval.ModelStabilityFailureEvidence
	if err = decodeStrictJSONFile(stabilityPath, &failure); err != nil {
		t.Fatal(err)
	}
	if failure.Version != agenteval.ModelStabilityFailureVersion || failure.Status != "failed" || failure.Stage != "execution" || failure.FailedRepeat != 1 || failure.CompletedRepeats != 0 || failure.RequiredRepeats != 5 || failure.Plan != identity {
		t.Fatalf("failure marker=%+v", failure)
	}
}

func TestGenerateReleaseManifestWritesImmutableCompleteArtifact(t *testing.T) {
	digest := func(value string) string { return string(harness.NewDigest([]byte(value))) }
	directory := t.TempDir()
	input, sourcePath, provenancePath, evidenceIndexPath, binaryPath, output := filepath.Join(directory, "manifest-spec.json"), filepath.Join(directory, "source-manifest.json"), filepath.Join(directory, "build-provenance.json"), filepath.Join(directory, "evidence-index.json"), filepath.Join(directory, "domainry-agent"), filepath.Join(directory, "release-manifest.json")
	fixtureSource := filepath.Join(directory, "main.go")
	if err := os.WriteFile(fixtureSource, []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-buildvcs=false", "-o", binaryPath, fixtureSource)
	if commandOutput, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build manifest fixture: %v: %s", err, commandOutput)
	}
	binaryRaw, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	dependencyIdentity, err := releaseartifact.InspectProductionBinaryDependencies(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	source, err := releasegovernance.NewSourceManifest(releasegovernance.SourceManifestSpec{
		Version: releasegovernance.SourceManifestVersion, SourceCommit: "commit-1", MainPackage: "./cmd/domainry-agent", GoVersion: runtime.Version(),
		Files: []releasegovernance.SourceFile{{Path: "go.mod", Category: "module", SHA256: releasegovernance.SourceFileDigest([]byte("module")), Bytes: 6}},
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := releaseartifact.ProductionBuildPolicy{}
	commandDigest, err := policy.CommandDigest(source.MainPackage())
	if err != nil {
		t.Fatal(err)
	}
	provenance, err := releasegovernance.NewBuildProvenance(releasegovernance.BuildProvenanceSpec{
		Version: releasegovernance.BuildProvenanceVersion, SourceManifestDigest: source.Digest(), SourceCommit: source.SourceCommit(), MainPackage: source.MainPackage(), GoVersion: source.Spec().GoVersion,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, BuildFlags: policy.Flags(), BuildCommandDigest: commandDigest,
		DependencyGraphDigest: dependencyIdentity.Digest, DependencyCount: dependencyIdentity.Count,
		SourceFileCount: 1, SourceBytes: 6, BinarySHA256: releasegovernance.SourceFileDigest(binaryRaw), BinaryBytes: int64(len(binaryRaw)),
	})
	if err != nil {
		t.Fatal(err)
	}
	evidenceIndex, err := releaseartifact.NewEvidenceIndex(releaseartifact.EvidenceIndexVersion, []releaseartifact.EvidenceArtifact{{
		Path: "docs/benchmarks/gate.json", Kind: "evaluation_report", SHA256: digest("gate-artifact"), Bytes: 1,
		Command: "domainry-agent-eval -release-input gate-input.json", SourceCommit: source.SourceCommit(), SourceManifestDigest: source.Digest(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	spec := releasegovernance.ManifestSpec{
		Version: "release-1", AgentBinaryCommit: "commit-1", AgentBinaryDigest: releasegovernance.SourceFileDigest(binaryRaw), AgentSourceDigest: source.Digest(), BuildProvenanceDigest: provenance.Digest(), HarnessVersion: "harness-v1", SDKVersion: "sdk-v1",
		SchemaDigest: digest("schema"), HarnessSpecDigest: digest("spec"), ModelConfigDigest: digest("model"), PromptDigest: digest("prompt"),
		ToolCatalogDigest: digest("tools"), PolicyDigest: digest("policy"), ContextMemoryDigest: digest("context-memory"), ChangedComponents: []string{"model"}, TaskSetDigest: digest("tasks"), PriceTableDigest: digest("prices"), ModelTapeDigest: digest("tape"), EvidenceIndexDigest: evidenceIndex.Digest,
		EvaluationReports: releasegovernance.EvaluationReports{
			Development: digest("development"), Holdout: digest("holdout"), Gate: digest("gate"),
			ProviderCacheDevelopment: digest("cache-development"), ProviderCacheHoldout: digest("cache-holdout"),
			MemoryDevelopment: digest("memory-development"), MemoryHoldout: digest("memory-holdout"),
			CompactionDevelopment: digest("compaction-development"), CompactionHoldout: digest("compaction-holdout"),
		},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(input, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sourceRaw, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(sourcePath, sourceRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	provenanceRaw, err := json.Marshal(provenance)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(provenancePath, provenanceRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	evidenceIndexRaw, err := json.Marshal(evidenceIndex)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(evidenceIndexPath, evidenceIndexRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := generateReleaseManifest(input, sourcePath, provenancePath, evidenceIndexPath, binaryPath, output)
	if err != nil || !manifest.Valid() {
		t.Fatalf("manifest=%+v err=%v", manifest, err)
	}
	stored, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	var decoded releasegovernance.Manifest
	if err = json.Unmarshal(stored, &decoded); err != nil || decoded.Digest() != manifest.Digest() {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	if _, err = generateReleaseManifest(input, sourcePath, provenancePath, evidenceIndexPath, binaryPath, output); err == nil {
		t.Fatal("immutable Release Manifest output was overwritten")
	}
}

func TestConfiguredExternalModelSourceUsesProductionModelIdentity(t *testing.T) {
	for _, name := range []string{
		"AGENT_CONVERSATION_PROVIDER", "AGENT_CONVERSATION_PROTOCOL", "AGENT_CONVERSATION_BASE_URL", "AGENT_CONVERSATION_MODEL_URL",
		"AGENT_CONVERSATION_MODEL_API_KEY", "AGENT_CONVERSATION_MODEL", "AGENT_CONVERSATION_MAX_OUTPUT_TOKENS",
		"AGENT_CONVERSATION_CONTEXT_TOKENS", "AGENT_CONVERSATION_REASONING_EFFORTS", "AGENT_CONVERSATION_REASONING_EFFORT",
		"AGENT_CONVERSATION_NO_TOOL_REASONING_EFFORT", "AGENT_CONVERSATION_NO_TOOL_MAX_OUTPUT_TOKENS",
		"AGENT_CONVERSATION_STRUCTURED_OUTPUT", "AGENT_CONVERSATION_TOOL_CHOICE_MODE", "AGENT_CONVERSATION_PRICE_TIER", "AGENT_CONVERSATION_CHAT_MAX_OUTPUT_TOKENS_FIELD",
	} {
		t.Setenv(name, "")
	}
	if _, _, err := configuredExternalModelSource(); err == nil || !strings.Contains(err.Error(), "complete AGENT_CONVERSATION") {
		t.Fatalf("incomplete live model configuration was accepted: %v", err)
	}

	t.Setenv("AGENT_CONVERSATION_PROVIDER", "compatible")
	t.Setenv("AGENT_CONVERSATION_PROTOCOL", "responses")
	t.Setenv("AGENT_CONVERSATION_MODEL_URL", "https://models.example.test/v1/responses")
	t.Setenv("AGENT_CONVERSATION_MODEL", "frontier-live")
	t.Setenv("AGENT_CONVERSATION_MAX_OUTPUT_TOKENS", "8192")
	t.Setenv("AGENT_CONVERSATION_CONTEXT_TOKENS", "128000")
	t.Setenv("AGENT_CONVERSATION_REASONING_EFFORTS", "high,low")
	t.Setenv("AGENT_CONVERSATION_REASONING_EFFORT", "high")
	t.Setenv("AGENT_CONVERSATION_NO_TOOL_REASONING_EFFORT", "low")
	t.Setenv("AGENT_CONVERSATION_NO_TOOL_MAX_OUTPUT_TOKENS", "1024")
	source, spec, err := configuredExternalModelSource()
	if err != nil {
		t.Fatal(err)
	}
	if source == nil || spec.Provider != "compatible" || spec.Protocol != "responses" || spec.Model != "frontier-live" || spec.Fingerprint == "" || spec.ReasoningEffort != "high" {
		t.Fatalf("source=%+v spec=%+v", source, spec)
	}
}

func TestConfiguredProductionModelRegistryBindsOfficialPricing(t *testing.T) {
	for name, value := range map[string]string{
		"AGENT_CONVERSATION_PROVIDER":                     "gateway",
		"AGENT_CONVERSATION_PROTOCOL":                     "chat_completions",
		"AGENT_CONVERSATION_BASE_URL":                     "https://models.example.test",
		"AGENT_CONVERSATION_MODEL_URL":                    "",
		"AGENT_CONVERSATION_MODEL_API_KEY":                "test-key",
		"AGENT_CONVERSATION_MAX_OUTPUT_TOKENS":            "8192",
		"AGENT_CONVERSATION_CONTEXT_TOKENS":               "1000000",
		"AGENT_CONVERSATION_REASONING_EFFORTS":            "high,low",
		"AGENT_CONVERSATION_REASONING_EFFORT":             "high",
		"AGENT_CONVERSATION_NO_TOOL_REASONING_EFFORT":     "low",
		"AGENT_CONVERSATION_NO_TOOL_MAX_OUTPUT_TOKENS":    "1024",
		"AGENT_CONVERSATION_STRUCTURED_OUTPUT":            "true",
		"AGENT_CONVERSATION_TOOL_CHOICE_MODE":             "strict_exact",
		"AGENT_CONVERSATION_CHAT_MAX_OUTPUT_TOKENS_FIELD": "max_tokens",
		"AGENT_CONVERSATION_PRICE_TIER":                   "",
	} {
		t.Setenv(name, value)
	}

	t.Setenv("AGENT_CONVERSATION_MODEL", "glm-5.3")
	config, _, _, err := configuredProductionModelRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if config.UsagePricing == nil || config.UsagePricing.RateKey != "zai/glm-5.3/standard" || config.ToolChoiceMode != modeladapter.ConversationToolChoiceStrictExact {
		t.Fatalf("GLM pricing=%+v", config.UsagePricing)
	}

	t.Setenv("AGENT_CONVERSATION_MODEL", "deepseek-v4-pro")
	if _, _, _, err = configuredProductionModelRegistry(); err == nil || !strings.Contains(err.Error(), "explicit official price tier") {
		t.Fatalf("DeepSeek without price tier err=%v", err)
	}
	t.Setenv("AGENT_CONVERSATION_PRICE_TIER", "off_peak")
	config, _, _, err = configuredProductionModelRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if config.UsagePricing == nil || config.UsagePricing.RateKey != "deepseek/deepseek-v4-pro/off_peak" {
		t.Fatalf("DeepSeek pricing=%+v", config.UsagePricing)
	}

	t.Setenv("AGENT_CONVERSATION_MODEL", "deepseek-v4-flash")
	config, _, _, err = configuredProductionModelRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if config.UsagePricing == nil || config.UsagePricing.RateKey != "deepseek/deepseek-v4-flash/off_peak" {
		t.Fatalf("DeepSeek Flash pricing=%+v", config.UsagePricing)
	}

	t.Setenv("AGENT_CONVERSATION_MODEL", "glm-5.3")
	t.Setenv("AGENT_CONVERSATION_PRICE_TIER", "")
	t.Setenv("AGENT_CONVERSATION_NO_TOOL_MAX_OUTPUT_TOKENS", "8192")
	if _, _, _, err = configuredProductionModelRegistry(); err == nil || !strings.Contains(err.Error(), "invalid no-Tool conversation output token limit") {
		t.Fatalf("non-narrow production no-Tool cap was accepted: %v", err)
	}
}
