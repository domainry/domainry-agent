package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	modeladapter "github.com/domainry/domainry-agent/internal/adapters/model"
	"github.com/domainry/domainry-agent/internal/agenteval"
	"github.com/domainry/domainry-agent/internal/agentevalpostgres"
	"github.com/domainry/domainry-agent/internal/agentevalsqlite"
	"github.com/domainry/domainry-agent/internal/releaseartifact"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

func main() {
	input := flag.String("input", "", "path to a Domainry Agent Eval suite JSON file")
	stabilityInput := flag.String("stability-input", "", "optional repeated-model stability evidence used with -input")
	releaseInput := flag.String("release-input", "", "path to a continuous release-gate evidence JSON file")
	releaseOutput := flag.String("release-output", "", "new path for the immutable Continuous Gate report JSON")
	manifestInput := flag.String("manifest-input", "", "path to a complete Release Manifest spec JSON file")
	manifestOutput := flag.String("manifest-output", "", "new path for the immutable content-addressed Release Manifest JSON")
	manifestSource := flag.String("manifest-source", "", "path to the immutable Source Manifest bound by -manifest-input")
	manifestProvenance := flag.String("manifest-provenance", "", "path to the immutable Build Provenance bound by -manifest-input")
	manifestEvidenceIndex := flag.String("manifest-evidence-index", "", "path to the release-ready Evidence Index bound by -manifest-input")
	manifestBinary := flag.String("manifest-binary", "", "path to the built Agent binary bound by -manifest-input")
	productionBuildRoot := flag.String("production-build-root", "", "repository root copied into a verified source snapshot for one production build")
	productionBuildPackage := flag.String("production-build-package", "./cmd/domainry-agent", "production main package selected by -production-build-root")
	productionCandidateDirectory := flag.String("production-candidate-dir", "", "new directory for the binary, Source Manifest, and Build Provenance")
	candidateRoot := flag.String("candidate-root", "", "repository root used to build Source Manifest and worktree inventory")
	candidatePackage := flag.String("candidate-package", "./cmd/domainry-agent", "production main package selected by -candidate-root")
	sourceOutput := flag.String("source-output", "", "new path for the immutable Source Manifest JSON")
	inventoryOutput := flag.String("inventory-output", "", "new path for the release-candidate worktree inventory JSON")
	deletionDecisions := flag.String("deletion-decisions", "", "optional JSON map of repository-relative deleted paths to confirmed reasons")
	evidenceIndexInput := flag.String("evidence-index-input", "", "path to an Evidence Index specification JSON")
	evidenceIndexOutput := flag.String("evidence-index-output", "", "new path for the content-addressed Evidence Index JSON")
	providerCacheInput := flag.String("provider-cache-input", "", "path to a frozen live Provider Cache experiment JSON")
	providerCacheOutput := flag.String("provider-cache-output", "", "new path for immutable Provider Cache evidence")
	modelQualityInput := flag.String("model-quality-input", "", "path to frozen batch Model Quality assessments")
	modelQualityOutput := flag.String("model-quality-output", "", "new path for immutable Model Quality evidence")
	compactionInput := flag.String("compaction-input", "", "path to frozen production Compaction runtime and semantic evidence")
	compactionOutput := flag.String("compaction-output", "", "new path for immutable Compaction evidence")
	coreRoot := flag.String("core-root", "", "new directory for an isolated seven-category core evaluation")
	coreSplit := flag.String("core-split", "development", "core evaluation split: development or holdout")
	suiteOutput := flag.String("suite-output", "", "new path for the executed core suite JSON")
	reportOutput := flag.String("report-output", "", "new path for the executed core report JSON")
	providerOutput := flag.String("provider-output", "", "new path for redacted external Provider call evidence")
	stabilityOutput := flag.String("stability-output", "", "new path for immutable repeated-model stability evidence")
	stabilityRepeats := flag.Int("stability-repeats", 15, "number of isolated live suite repetitions")
	failureOutput := flag.String("failure-report", "", "new path for the deterministic failure distribution JSON")
	sourceCommit := flag.String("source-commit", "", "source commit evaluated by -core-root")
	baselineConfig := flag.String("baseline-config", "baseline-v01", "baseline configuration version for -core-root")
	domainryConfig := flag.String("domainry-config", "domainry-v01", "Domainry configuration version for -core-root")
	formalRelease := flag.Bool("formal-release", false, "allow the unseen Holdout split for a formal release candidate")
	liveProvider := flag.Bool("live-provider", false, "execute the core suite through the configured production HTTP Provider model")
	flag.Parse()
	modes := 0
	for _, value := range []string{*input, *coreRoot, *releaseInput, *manifestInput, *providerCacheInput, *modelQualityInput, *compactionInput, *productionBuildRoot, *candidateRoot, *evidenceIndexInput} {
		if value != "" {
			modes++
		}
	}
	if modes != 1 {
		fatal(fmt.Errorf("exactly one evaluation, release, candidate, or evidence-index input mode is required"))
	}
	if *stabilityInput != "" && *input == "" {
		fatal(fmt.Errorf("-stability-input is only valid with -input"))
	}
	if *manifestInput != "" {
		manifest, err := generateReleaseManifest(*manifestInput, *manifestSource, *manifestProvenance, *manifestEvidenceIndex, *manifestBinary, *manifestOutput)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(manifest); err != nil {
			fatal(err)
		}
		return
	}
	if *productionBuildRoot != "" {
		candidate, err := buildProductionCandidate(context.Background(), *productionBuildRoot, *productionBuildPackage, *productionCandidateDirectory)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(candidate); err != nil {
			fatal(err)
		}
		return
	}
	if *candidateRoot != "" {
		artifacts, err := buildReleaseCandidateArtifacts(context.Background(), *candidateRoot, *candidatePackage, *sourceOutput, *inventoryOutput, *deletionDecisions)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(artifacts); err != nil {
			fatal(err)
		}
		return
	}
	if *evidenceIndexInput != "" {
		index, err := buildEvidenceIndex(context.Background(), ".", *evidenceIndexInput, *evidenceIndexOutput)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(index); err != nil {
			fatal(err)
		}
		return
	}
	if *releaseInput != "" {
		report, err := scoreRelease(*releaseInput, *releaseOutput)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(report); err != nil {
			fatal(err)
		}
		if !report.Passed {
			os.Exit(1)
		}
		return
	}
	if *providerCacheInput != "" {
		result, err := runProviderCacheExperiment(context.Background(), *providerCacheInput, *providerCacheOutput)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(result); err != nil {
			fatal(err)
		}
		if !result.Passed {
			os.Exit(1)
		}
		return
	}
	if *modelQualityInput != "" {
		result, err := buildModelQualityEvidence(*modelQualityInput, *modelQualityOutput)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(result); err != nil {
			fatal(err)
		}
		if !result.Passed {
			os.Exit(1)
		}
		return
	}
	if *compactionInput != "" {
		result, err := buildCompactionEvidence(*compactionInput, *compactionOutput)
		if err != nil {
			fatal(err)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err = encoder.Encode(result); err != nil {
			fatal(err)
		}
		if !result.Passed {
			os.Exit(1)
		}
		return
	}
	if *coreRoot != "" {
		runCore(*coreRoot, *coreSplit, *suiteOutput, *reportOutput, *providerOutput, *stabilityOutput, *failureOutput, *sourceCommit, *baselineConfig, *domainryConfig, *stabilityRepeats, *formalRelease, *liveProvider)
		return
	}
	scoreSuite(*input, *stabilityInput, *failureOutput)
}

type modelQualityEvidenceInput struct {
	Suite          agenteval.Suite                       `json:"suite"`
	ProviderCalls  []agenteval.ExternalProviderCallBatch `json:"provider_calls"`
	VerifierSHA256 string                                `json:"verifier_sha256"`
	Observations   []agenteval.ModelQualityObservation   `json:"observations"`
}

type modelQualityEvidenceResult struct {
	Evidence agenteval.ModelQualityEvidence `json:"evidence"`
	Report   agenteval.ModelQualityReport   `json:"report"`
	Passed   bool                           `json:"passed"`
	Failures []string                       `json:"failures,omitempty"`
}

// buildModelQualityEvidence owns one batch boundary: all scored observations
// and all Provider receipts are decoded, canonicalized, verified and persisted
// together. It deliberately exposes no single-case I/O method that a caller
// could turn into an N+1 evidence pipeline.
func buildModelQualityEvidence(input, output string) (modelQualityEvidenceResult, error) {
	if strings.TrimSpace(output) == "" {
		return modelQualityEvidenceResult{}, fmt.Errorf("-model-quality-output is required with -model-quality-input")
	}
	var spec modelQualityEvidenceInput
	if err := decodeStrictJSONFile(input, &spec); err != nil {
		return modelQualityEvidenceResult{}, fmt.Errorf("decode Model Quality evidence input: %w", err)
	}
	evaluator := agenteval.NewModelQualityEvaluator()
	evidence, err := evaluator.Build(spec.Suite, spec.VerifierSHA256, spec.Observations)
	if err != nil {
		return modelQualityEvidenceResult{}, fmt.Errorf("build Model Quality evidence: %w", err)
	}
	report, err := evaluator.Verify(spec.Suite, spec.ProviderCalls, spec.VerifierSHA256, evidence)
	if err != nil {
		return modelQualityEvidenceResult{}, fmt.Errorf("verify Model Quality evidence: %w", err)
	}
	failures := agenteval.ModelQualityGateFailures(report, spec.Suite.Gates)
	result := modelQualityEvidenceResult{Evidence: evidence, Report: report, Passed: len(failures) == 0, Failures: failures}
	if err = writeNewJSON(output, evidence); err != nil {
		return modelQualityEvidenceResult{}, fmt.Errorf("write Model Quality evidence: %w", err)
	}
	return result, nil
}

type providerCacheExperimentInput struct {
	Suite      agenteval.Suite                       `json:"suite"`
	PriceTable agenteval.ProviderCachePriceTable     `json:"price_table"`
	Experiment agenteval.ProviderCacheExperimentSpec `json:"experiment"`
}

type compactionEvidenceInput struct {
	Suite          agenteval.Suite                          `json:"suite"`
	VerifierSHA256 string                                   `json:"verifier_sha256"`
	EndpointSHA256 string                                   `json:"endpoint_sha256"`
	Runtime        []agenteval.CompactionRuntimeRecord      `json:"runtime"`
	Assessments    []agenteval.CompactionSemanticAssessment `json:"assessments"`
}

type compactionEvidenceResult struct {
	Evidence agenteval.CompactionEvidence `json:"evidence"`
	Report   agenteval.CompactionReport   `json:"report"`
	Passed   bool                         `json:"passed"`
	Failures []string                     `json:"failures,omitempty"`
}

func buildCompactionEvidence(input, output string) (compactionEvidenceResult, error) {
	if strings.TrimSpace(output) == "" {
		return compactionEvidenceResult{}, fmt.Errorf("-compaction-output is required with -compaction-input")
	}
	var spec compactionEvidenceInput
	if err := decodeStrictJSONFile(input, &spec); err != nil {
		return compactionEvidenceResult{}, fmt.Errorf("decode Compaction evidence input: %w", err)
	}
	evaluator := agenteval.NewCompactionEvaluator()
	evidence, err := evaluator.Build(spec.Suite, spec.VerifierSHA256, spec.EndpointSHA256, spec.Runtime, spec.Assessments)
	if err != nil {
		return compactionEvidenceResult{}, fmt.Errorf("build Compaction evidence: %w", err)
	}
	report, err := evaluator.Verify(spec.Suite, spec.VerifierSHA256, spec.EndpointSHA256, evidence)
	if err != nil {
		return compactionEvidenceResult{}, fmt.Errorf("verify Compaction evidence: %w", err)
	}
	failures := agenteval.CompactionGateFailures(report)
	result := compactionEvidenceResult{Evidence: evidence, Report: report, Passed: len(failures) == 0, Failures: failures}
	if err = writeNewJSON(output, evidence); err != nil {
		return compactionEvidenceResult{}, fmt.Errorf("write Compaction evidence: %w", err)
	}
	return result, nil
}

func runProviderCacheExperiment(ctx context.Context, input, output string) (agenteval.ProviderCacheExperimentResult, error) {
	if strings.TrimSpace(output) == "" {
		return agenteval.ProviderCacheExperimentResult{}, fmt.Errorf("-provider-cache-output is required with -provider-cache-input")
	}
	var spec providerCacheExperimentInput
	if err := decodeStrictJSONFile(input, &spec); err != nil {
		return agenteval.ProviderCacheExperimentResult{}, fmt.Errorf("decode Provider Cache experiment: %w", err)
	}
	config, registry, _, err := configuredProductionModelRegistry()
	if err != nil {
		return agenteval.ProviderCacheExperimentResult{}, err
	}
	factory := agenteval.ProviderCacheModelFactoryFunc(func(_ context.Context, _ string) (agentsdk.ConversationModel, error) {
		return registry.NewModelAdapter(config)
	})
	runner, err := agenteval.NewProviderCacheExperimentRunner(factory, spec.PriceTable)
	if err != nil {
		return agenteval.ProviderCacheExperimentResult{}, fmt.Errorf("construct Provider Cache experiment runner: %w", err)
	}
	result, err := runner.Run(ctx, spec.Suite, spec.Experiment)
	if err != nil {
		return agenteval.ProviderCacheExperimentResult{}, err
	}
	if err = writeNewJSON(output, result.Evidence); err != nil {
		return agenteval.ProviderCacheExperimentResult{}, fmt.Errorf("write Provider Cache evidence: %w", err)
	}
	return result, nil
}

func generateReleaseManifest(input, sourcePath, provenancePath, evidenceIndexPath, binaryPath, output string) (releasegovernance.Manifest, error) {
	if strings.TrimSpace(output) == "" || strings.TrimSpace(sourcePath) == "" || strings.TrimSpace(provenancePath) == "" || strings.TrimSpace(evidenceIndexPath) == "" || strings.TrimSpace(binaryPath) == "" {
		return releasegovernance.Manifest{}, fmt.Errorf("-manifest-source, -manifest-provenance, -manifest-evidence-index, -manifest-binary and -manifest-output are required with -manifest-input")
	}
	var spec releasegovernance.ManifestSpec
	if err := decodeStrictJSONFile(input, &spec); err != nil {
		return releasegovernance.Manifest{}, fmt.Errorf("decode Release Manifest spec: %w", err)
	}
	manifest, err := releasegovernance.NewManifest(spec)
	if err != nil {
		return releasegovernance.Manifest{}, err
	}
	source, err := releaseartifact.DecodeSourceManifestFile(sourcePath)
	if err != nil {
		return releasegovernance.Manifest{}, err
	}
	provenance, err := releaseartifact.DecodeBuildProvenanceFile(provenancePath)
	if err != nil {
		return releasegovernance.Manifest{}, err
	}
	evidenceIndex, err := releaseartifact.DecodeEvidenceIndexFile(evidenceIndexPath)
	if err != nil {
		return releasegovernance.Manifest{}, err
	}
	if err = (releaseartifact.ReleaseManifestVerifier{}).Verify(manifest, source, provenance, evidenceIndex, binaryPath); err != nil {
		return releasegovernance.Manifest{}, fmt.Errorf("verify Release Manifest inputs: %w", err)
	}
	if err = writeNewJSON(output, manifest); err != nil {
		return releasegovernance.Manifest{}, err
	}
	return manifest, nil
}

func buildProductionCandidate(ctx context.Context, root, mainPackage, output string) (releaseartifact.ProductionCandidate, error) {
	if strings.TrimSpace(output) == "" {
		return releaseartifact.ProductionCandidate{}, fmt.Errorf("-production-candidate-dir is required with -production-build-root")
	}
	builder, err := releaseartifact.NewProductionBuilder(releaseartifact.HermeticBuildCommandRunner{}, 0)
	if err != nil {
		return releaseartifact.ProductionCandidate{}, err
	}
	candidate, err := builder.Build(ctx, root, mainPackage, output)
	if err != nil {
		return releaseartifact.ProductionCandidate{}, fmt.Errorf("build Production candidate: %w", err)
	}
	return candidate, nil
}

type releaseCandidateArtifacts struct {
	SourceManifest releasegovernance.SourceManifest   `json:"source_manifest"`
	Inventory      releaseartifact.CandidateInventory `json:"inventory"`
}

func buildReleaseCandidateArtifacts(ctx context.Context, root, mainPackage, sourceOutput, inventoryOutput, deletionInput string) (releaseCandidateArtifacts, error) {
	if strings.TrimSpace(sourceOutput) == "" || strings.TrimSpace(inventoryOutput) == "" {
		return releaseCandidateArtifacts{}, fmt.Errorf("-source-output and -inventory-output are required with -candidate-root")
	}
	deletions := map[string]string{}
	if strings.TrimSpace(deletionInput) != "" {
		if err := decodeStrictJSONFile(deletionInput, &deletions); err != nil {
			return releaseCandidateArtifacts{}, fmt.Errorf("decode deletion decisions: %w", err)
		}
	}
	sourceBuilder, err := releaseartifact.NewSourceManifestBuilder(releaseartifact.ExecCommandRunner{}, 0)
	if err != nil {
		return releaseCandidateArtifacts{}, err
	}
	source, err := sourceBuilder.Build(ctx, root, mainPackage)
	if err != nil {
		return releaseCandidateArtifacts{}, fmt.Errorf("build Source Manifest: %w", err)
	}
	inventoryBuilder, err := releaseartifact.NewCandidateInventoryBuilder(releaseartifact.ExecCommandRunner{}, 0)
	if err != nil {
		return releaseCandidateArtifacts{}, err
	}
	generatedArtifacts, err := candidateGeneratedArtifactPaths(root, sourceOutput, inventoryOutput)
	if err != nil {
		return releaseCandidateArtifacts{}, err
	}
	inventory, err := inventoryBuilder.Build(ctx, root, deletions, generatedArtifacts)
	if err != nil {
		return releaseCandidateArtifacts{}, fmt.Errorf("build release candidate inventory: %w", err)
	}
	if err = writeNewJSON(sourceOutput, source); err != nil {
		return releaseCandidateArtifacts{}, fmt.Errorf("write Source Manifest: %w", err)
	}
	if err = writeNewJSON(inventoryOutput, inventory); err != nil {
		return releaseCandidateArtifacts{}, fmt.Errorf("write release candidate inventory: %w", err)
	}
	return releaseCandidateArtifacts{SourceManifest: source, Inventory: inventory}, nil
}

func candidateGeneratedArtifactPaths(root string, outputs ...string) ([]string, error) {
	root, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return nil, fmt.Errorf("resolve release candidate root: %w", err)
	}
	paths := make([]string, 0, len(outputs))
	for _, output := range outputs {
		absolute, err := filepath.Abs(strings.TrimSpace(output))
		if err != nil {
			return nil, fmt.Errorf("resolve release candidate artifact %s: %w", output, err)
		}
		relative, err := filepath.Rel(root, absolute)
		if err != nil {
			return nil, fmt.Errorf("relativize release candidate artifact %s: %w", output, err)
		}
		if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		paths = append(paths, filepath.ToSlash(relative))
	}
	return paths, nil
}

func buildEvidenceIndex(ctx context.Context, root, input, output string) (releaseartifact.EvidenceIndex, error) {
	if strings.TrimSpace(output) == "" {
		return releaseartifact.EvidenceIndex{}, fmt.Errorf("-evidence-index-output is required with -evidence-index-input")
	}
	var spec releaseartifact.EvidenceIndexSpec
	if err := decodeStrictJSONFile(input, &spec); err != nil {
		return releaseartifact.EvidenceIndex{}, fmt.Errorf("decode Evidence Index specification: %w", err)
	}
	builder, err := releaseartifact.NewEvidenceIndexBuilder(0)
	if err != nil {
		return releaseartifact.EvidenceIndex{}, err
	}
	index, err := builder.Build(ctx, root, spec)
	if err != nil {
		return releaseartifact.EvidenceIndex{}, err
	}
	if err = writeNewJSON(output, index); err != nil {
		return releaseartifact.EvidenceIndex{}, fmt.Errorf("write Evidence Index: %w", err)
	}
	return index, nil
}

func scoreRelease(input, output string) (agenteval.ContinuousGateReport, error) {
	if strings.TrimSpace(output) == "" {
		return agenteval.ContinuousGateReport{}, fmt.Errorf("-release-output is required with -release-input")
	}
	var request agenteval.ContinuousGateRequest
	if err := decodeStrictJSONFile(input, &request); err != nil {
		return agenteval.ContinuousGateReport{}, err
	}
	report, err := agenteval.NewContinuousEvaluationGate().Evaluate(request)
	if err != nil {
		return agenteval.ContinuousGateReport{}, err
	}
	if err = writeNewJSON(output, report); err != nil {
		return agenteval.ContinuousGateReport{}, fmt.Errorf("write immutable Continuous Gate report: %w", err)
	}
	return report, nil
}

func scoreSuite(input, stabilityInput, failureOutput string) {
	raw, err := os.ReadFile(input)
	if err != nil {
		fatal(err)
	}
	var suite agenteval.Suite
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&suite); err != nil {
		fatal(err)
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("input contains multiple JSON values")
		}
		fatal(err)
	}
	var stability *agenteval.ModelStabilityEvidence
	if strings.TrimSpace(stabilityInput) != "" {
		var evidence agenteval.ModelStabilityEvidence
		if err = decodeStrictJSONFile(stabilityInput, &evidence); err != nil {
			fatal(fmt.Errorf("decode repeated-model stability evidence: %w", err))
		}
		stability = &evidence
	}
	var report agenteval.Report
	var repeatedDistribution *agenteval.FailureDistribution
	if stability == nil {
		report, err = agenteval.Evaluate(suite)
	} else if failureOutput != "" {
		var distribution agenteval.FailureDistribution
		report, distribution, err = agenteval.NewFailureDistributionAnalyzer().AnalyzeRepeatedWithReport(suite, stability.EndpointSHA256, *stability)
		repeatedDistribution = &distribution
	} else {
		report, err = agenteval.NewModelStabilityEvaluator().EvaluateRepeated(suite, stability.EndpointSHA256, *stability)
	}
	if err != nil {
		fatal(err)
	}
	if failureOutput != "" {
		var distribution agenteval.FailureDistribution
		var distributionErr error
		if stability == nil {
			distribution, distributionErr = agenteval.AnalyzeFailureDistribution(suite)
		} else {
			distribution = *repeatedDistribution
		}
		if distributionErr != nil {
			fatal(distributionErr)
		}
		if distributionErr = writeNewJSON(failureOutput, distribution); distributionErr != nil {
			fatal(distributionErr)
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err != nil {
		fatal(err)
	}
	if !report.Passed {
		os.Exit(1)
	}
}

func runCore(root, split, suiteOutput, reportOutput, providerOutput, stabilityOutput, failureOutput, sourceCommit, baselineConfig, domainryConfig string, stabilityRepeats int, formalRelease, liveProvider bool) {
	if suiteOutput == "" || reportOutput == "" || sourceCommit == "" {
		fatal(fmt.Errorf("-suite-output, -report-output and -source-commit are required with -core-root"))
	}
	if liveProvider && providerOutput == "" {
		fatal(fmt.Errorf("-provider-output is required with -live-provider"))
	}
	if liveProvider && stabilityOutput == "" {
		fatal(fmt.Errorf("-stability-output is required with -live-provider"))
	}
	if !liveProvider && (providerOutput != "" || stabilityOutput != "") {
		fatal(fmt.Errorf("-provider-output and -stability-output are only valid with -live-provider"))
	}
	outputs := []string{suiteOutput, reportOutput, failureOutput}
	if liveProvider {
		outputs = append(outputs, providerOutput, stabilityOutput)
	}
	if err := prepareNewJSONOutputs(outputs...); err != nil {
		fatal(fmt.Errorf("preflight core evaluation outputs: %w", err))
	}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "v01-eval-runtime", TenantID: "v01-eval-tenant", UserID: "v01-eval-user"}
	modelSpec := agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "v01-deterministic", Fingerprint: "v01-deterministic-1", ReasoningEffort: "high"}
	models := agentevalsqlite.NewSimulatedEvaluationModelSource()
	if liveProvider {
		var err error
		models, modelSpec, err = configuredExternalModelSource()
		if err != nil {
			fatal(err)
		}
	}
	var dsn string
	if liveProvider {
		dsn = strings.TrimSpace(os.Getenv(agentevalpostgres.DSNEnvironment))
		if dsn == "" {
			fatal(fmt.Errorf("%s is required with -live-provider", agentevalpostgres.DSNEnvironment))
		}
	}
	timeoutMillis := int64(60_000)
	if liveProvider {
		// High-reasoning production models can legitimately exceed one minute.
		// This is a hard execution ceiling, not the latency quality gate; the
		// latter remains enforced from measured p95/p99 evidence.
		timeoutMillis = 180_000
	}
	options := agenteval.CorePlanOptions{
		SourceCommit: sourceCommit, BaselineConfigVersion: baselineConfig, DomainryConfigVersion: domainryConfig,
		Model:  modelSpec,
		Budget: agenteval.Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 128_000, MaxOutputTokens: 32_000, TimeoutMillis: timeoutMillis},
	}
	var plan agenteval.Plan
	var err error
	switch split {
	case "development":
		plan, err = agenteval.NewCoreDevelopmentPlan(options)
	case "holdout":
		if !formalRelease || !liveProvider {
			fatal(fmt.Errorf("Holdout is sealed for a live formal release candidate; pass both -formal-release and -live-provider"))
		}
		plan, err = agenteval.NewCoreHoldoutPlan(options)
	default:
		fatal(fmt.Errorf("-core-split must be development or holdout"))
	}
	if err != nil {
		fatal(err)
	}
	minimumStabilityRepeats, err := agenteval.MinimumModelStabilityRepeats(plan)
	if err != nil {
		fatal(err)
	}
	if liveProvider && stabilityRepeats < minimumStabilityRepeats {
		fatal(fmt.Errorf("-stability-repeats must be at least the frozen gate minimum %d", minimumStabilityRepeats))
	}
	var suite agenteval.Suite
	var providerCalls []agenteval.ExternalProviderCallBatch
	var stability agenteval.ModelStabilityEvidence
	if liveProvider {
		factory := agenteval.StabilityDriverFactoryFunc(func(_ context.Context, repeat int) (agenteval.Driver, error) {
			repeatRoot := filepath.Join(root, "stability", fmt.Sprintf("repeat-%03d", repeat))
			driver, driverErr := agentevalpostgres.NewCoreDriver(repeatRoot, dsn, authority, models)
			if driverErr != nil {
				return nil, fmt.Errorf("construct PostgreSQL core Driver: %w", driverErr)
			}
			return driver, nil
		})
		stabilityRunner, runnerErr := agenteval.NewModelStabilityRunner(factory, agenteval.CoreChecker{})
		if runnerErr != nil {
			fatal(runnerErr)
		}
		execution, executionErr := stabilityRunner.Run(context.Background(), plan, stabilityRepeats)
		if executionErr != nil {
			persistErr := persistFailedCoreRun(execution, stabilityRepeats, suiteOutput, reportOutput, providerOutput, stabilityOutput, failureOutput, executionErr)
			fatal(errors.Join(executionErr, persistErr))
		}
		suite, providerCalls, stability = execution.Suite, execution.ProviderCalls, execution.ModelStability
	} else {
		driver, driverErr := agentevalsqlite.NewCoreDriverWithModelSource(root, authority, models)
		if driverErr != nil {
			fatal(driverErr)
		}
		suite, err = agenteval.Execute(context.Background(), plan, driver, agenteval.CoreChecker{})
	}
	if err != nil {
		fatal(err)
	}
	var report agenteval.Report
	var repeatedDistribution *agenteval.FailureDistribution
	if liveProvider && failureOutput != "" {
		var distribution agenteval.FailureDistribution
		report, distribution, err = agenteval.NewFailureDistributionAnalyzer().AnalyzeRepeatedWithReport(suite, stability.EndpointSHA256, stability)
		repeatedDistribution = &distribution
	} else if liveProvider {
		report, err = agenteval.NewModelStabilityEvaluator().EvaluateRepeated(suite, stability.EndpointSHA256, stability)
	} else {
		report, err = agenteval.Evaluate(suite)
	}
	if err != nil {
		fatal(err)
	}
	if failureOutput != "" {
		var distribution agenteval.FailureDistribution
		var distributionErr error
		if liveProvider {
			distribution = *repeatedDistribution
		} else {
			distribution, distributionErr = agenteval.AnalyzeFailureDistribution(suite)
		}
		if distributionErr != nil {
			fatal(distributionErr)
		}
		if distributionErr = writeNewJSON(failureOutput, distribution); distributionErr != nil {
			fatal(distributionErr)
		}
	}
	if err = writeNewJSON(suiteOutput, suite); err != nil {
		fatal(err)
	}
	if err = writeNewJSON(reportOutput, report); err != nil {
		fatal(err)
	}
	if liveProvider {
		if err = writeNewJSON(providerOutput, providerCalls); err != nil {
			fatal(err)
		}
		if err = writeNewJSON(stabilityOutput, stability); err != nil {
			fatal(err)
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err != nil {
		fatal(err)
	}
	if !report.Passed {
		os.Exit(1)
	}
}

// prepareNewJSONOutputs owns the batch preflight for one evaluation. It
// creates every required parent before any Provider I/O, rejects duplicate or
// existing immutable targets, and probes each unique parent once so a full
// live run cannot finish only to discover an unusable evidence directory.
func prepareNewJSONOutputs(paths ...string) error {
	targets := make(map[string]struct{}, len(paths))
	parents := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("resolve output %q: %w", path, err)
		}
		absolute = filepath.Clean(absolute)
		if _, duplicate := targets[absolute]; duplicate {
			return fmt.Errorf("immutable evaluation output %q is duplicated", path)
		}
		targets[absolute] = struct{}{}
		if _, err = os.Lstat(absolute); err == nil {
			return fmt.Errorf("immutable evaluation output %q already exists", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect immutable evaluation output %q: %w", path, err)
		}
		parents[filepath.Dir(absolute)] = struct{}{}
	}
	for parent := range parents {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return fmt.Errorf("create evaluation output directory %q: %w", parent, err)
		}
		probe, err := os.CreateTemp(parent, ".domainry-agent-eval-preflight-*")
		if err != nil {
			return fmt.Errorf("probe evaluation output directory %q: %w", parent, err)
		}
		probeName := probe.Name()
		closeErr := probe.Close()
		removeErr := os.Remove(probeName)
		var cleanupErr error
		if closeErr != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("close evaluation output directory probe %q: %w", parent, closeErr))
		}
		if removeErr != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove evaluation output directory probe %q: %w", parent, removeErr))
		}
		if cleanupErr != nil {
			return cleanupErr
		}
	}
	return nil
}

func persistFailedCoreRun(execution agenteval.ModelStabilityExecution, requiredRepeats int, suiteOutput, reportOutput, providerOutput, stabilityOutput, failureOutput string, cause error) error {
	var report agenteval.Report
	primarySuiteSHA256 := ""
	if execution.CompletedRepeats > 0 {
		var err error
		report, err = agenteval.Evaluate(execution.Suite)
		if err != nil {
			return fmt.Errorf("evaluate primary suite after model stability failure: %w", err)
		}
		primarySuiteSHA256 = report.SuiteSHA256
	}
	failure, err := agenteval.NewModelStabilityFailureEvidence(execution, requiredRepeats, primarySuiteSHA256, cause)
	if err != nil {
		return fmt.Errorf("build model stability failure evidence: %w", err)
	}
	// Write the failure marker first. If a later immutable output cannot be
	// created, the evidence directory still records that this was not a passing
	// stability artifact, while the joined write error returns to the caller.
	if err = writeNewJSON(stabilityOutput, failure); err != nil {
		return err
	}
	if execution.CompletedRepeats == 0 {
		return nil
	}
	if err = writeNewJSON(suiteOutput, execution.Suite); err != nil {
		return err
	}
	if err = writeNewJSON(reportOutput, report); err != nil {
		return err
	}
	if err = writeNewJSON(providerOutput, execution.ProviderCalls); err != nil {
		return err
	}
	if failureOutput != "" {
		distribution, distributionErr := agenteval.AnalyzeFailureDistribution(execution.Suite)
		if distributionErr != nil {
			return fmt.Errorf("analyze primary suite after model stability failure: %w", distributionErr)
		}
		if distributionErr = writeNewJSON(failureOutput, distribution); distributionErr != nil {
			return distributionErr
		}
	}
	return nil
}

func configuredExternalModelSource() (*agentevalsqlite.EvaluationModelSource, agenteval.Model, error) {
	config, registry, spec, err := configuredProductionModelRegistry()
	if err != nil {
		return nil, agenteval.Model{}, err
	}
	source, err := agentevalsqlite.NewExternalEvaluationModelSource(agentevalsqlite.ExternalModelFactoryFunc(func(_ context.Context, _ agenteval.RunRequest) (agentsdk.ConversationModel, error) {
		return registry.NewModelAdapter(config)
	}))
	if err != nil {
		return nil, agenteval.Model{}, err
	}
	return source, spec, nil
}

func configuredProductionModelRegistry() (modeladapter.ConversationModelConfig, *modeladapter.FactoryRegistry, agenteval.Model, error) {
	config := modeladapter.ConversationModelConfigFromEnvironment()
	if !config.Configured() {
		return modeladapter.ConversationModelConfig{}, nil, agenteval.Model{}, fmt.Errorf("live evaluation requires a complete AGENT_CONVERSATION_* model configuration")
	}
	catalog := agenteval.FrozenOfficialModelPriceCatalog()
	rate, priced, err := catalog.Resolve(config.Model, os.Getenv("AGENT_CONVERSATION_PRICE_TIER"))
	if err != nil {
		return modeladapter.ConversationModelConfig{}, nil, agenteval.Model{}, fmt.Errorf("resolve frozen official model price: %w", err)
	}
	if priced {
		catalogSHA256, digestErr := catalog.SHA256()
		if digestErr != nil {
			return modeladapter.ConversationModelConfig{}, nil, agenteval.Model{}, fmt.Errorf("digest frozen official model prices: %w", digestErr)
		}
		config.UsagePricing = &modeladapter.ConversationUsagePricing{
			CatalogSHA256: catalogSHA256, RateKey: rate.Key, Currency: rate.Currency,
			InputMicrosPerMillion: rate.InputMicrosPerMillion, CacheReadMicrosPerMillion: rate.CacheReadMicrosPerMillion,
			CacheWriteMicrosPerMillion: rate.CacheWriteMicrosPerMillion, OutputMicrosPerMillion: rate.OutputMicrosPerMillion,
		}
	}
	registry, err := modeladapter.NewFactoryRegistry(modeladapter.NewHTTPFactory())
	if err != nil {
		return modeladapter.ConversationModelConfig{}, nil, agenteval.Model{}, err
	}
	probe, err := registry.NewModelAdapter(config)
	if err != nil {
		return modeladapter.ConversationModelConfig{}, nil, agenteval.Model{}, err
	}
	agentModel, ok := probe.(agentsdk.ConversationAgentModel)
	if !ok {
		return modeladapter.ConversationModelConfig{}, nil, agenteval.Model{}, fmt.Errorf("configured evaluation model does not implement the production Agent model boundary")
	}
	capabilities, ok := probe.(agentsdk.ConversationModelCapabilitiesProvider)
	if !ok {
		return modeladapter.ConversationModelConfig{}, nil, agenteval.Model{}, fmt.Errorf("configured evaluation model has no capability identity")
	}
	identity := agentModel.ConversationModelIdentity()
	spec := agenteval.Model{
		Provider: identity.Provider, Protocol: identity.Protocol, Model: identity.Model, Fingerprint: identity.Fingerprint,
		ReasoningEffort: capabilities.ConversationModelDefaultReasoningEffort(),
	}
	return config, registry, spec, nil
}

func writeNewJSON(path string, value any) (returnErr error) {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create immutable evaluation output %s: %w", path, err)
	}
	remove := true
	defer func() {
		if file != nil {
			returnErr = errors.Join(returnErr, file.Close())
		}
		if remove {
			returnErr = errors.Join(returnErr, os.Remove(path))
		}
	}()
	if _, err = file.Write(raw); err != nil {
		return fmt.Errorf("write immutable evaluation output %s: %w", path, err)
	}
	if err = file.Sync(); err != nil {
		return fmt.Errorf("sync immutable evaluation output %s: %w", path, err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("close immutable evaluation output %s: %w", path, err)
	}
	file = nil
	remove = false
	return nil
}

func decodeStrictJSONFile(path string, target any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(target); err != nil {
		return err
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("input contains multiple JSON values")
		}
		return err
	}
	return nil
}

func fatal(err error) {
	if _, printErr := fmt.Fprintln(os.Stderr, err); printErr != nil {
		os.Exit(3)
	}
	os.Exit(2)
}
