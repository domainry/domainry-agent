package agenteval

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

func TestReleaseQualityAttestationDerivesCacheMemoryAndCompactionFromOneGateReport(t *testing.T) {
	request := passingContinuousGateRequest()
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil || !report.Passed {
		t.Fatalf("report passed=%t err=%v", report.Passed, err)
	}
	reports, err := report.EvaluationReportDigests()
	if err != nil {
		t.Fatal(err)
	}
	spec := releasegovernance.ManifestSpec{
		Version: "quality-release", AgentBinaryCommit: report.SourceCommit, AgentBinaryDigest: digestText("binary"), AgentSourceDigest: report.SourceManifestDigest, BuildProvenanceDigest: digestText("provenance"),
		HarnessVersion: "harness-v1", SDKVersion: "sdk-v1", SchemaDigest: digestText("schema"), HarnessSpecDigest: request.Change.HarnessSpecDigest,
		ModelConfigDigest: request.Change.ModelConfigDigest, PromptDigest: request.Change.PromptDigest, ToolCatalogDigest: request.Change.ToolCatalogDigest,
		PolicyDigest: request.Change.PolicyDigest, ContextMemoryDigest: request.Change.ContextMemoryDigest, ChangedComponents: request.Change.Clone().ChangedComponents,
		TaskSetDigest: digestText("tasks"), PriceTableDigest: report.Models[0].PriceTableDigest,
		ModelTapeDigest: digestText("model-tape"), EvidenceIndexDigest: digestText("evidence-index"), EvaluationReports: reports,
	}
	manifest, err := releasegovernance.NewManifest(spec)
	if err != nil {
		t.Fatal(err)
	}
	attestation, err := NewReleaseQualityAttestation(manifest, report)
	if err != nil || !attestation.ValidFor(manifest) || !attestation.Passed() {
		t.Fatalf("attestation=%+v err=%v", attestation, err)
	}
	quality := attestation.Spec()
	if !quality.ProviderCachePassed || !quality.MemoryPassed || !quality.CompactionPassed || quality.ModelFamilies != 2 {
		t.Fatalf("quality=%+v", quality)
	}

	mismatchedSpec := manifest.Spec()
	mismatchedSpec.ContextMemoryDigest = digestText("different-context-memory")
	mismatched, err := releasegovernance.NewManifest(mismatchedSpec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewReleaseQualityAttestation(mismatched, report); err == nil || !strings.Contains(err.Error(), "change identity") {
		t.Fatalf("mismatched release change identity error=%v", err)
	}
	mismatchedSpec = manifest.Spec()
	mismatchedSpec.AgentSourceDigest = digestText("different-source-manifest")
	mismatched, err = releasegovernance.NewManifest(mismatchedSpec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewReleaseQualityAttestation(mismatched, report); err == nil || !strings.Contains(err.Error(), "source identity") {
		t.Fatalf("mismatched release source identity error=%v", err)
	}

	report.Models[0].DevelopmentCompaction.Arms[ArmDomainry] = CompactionArmReport{}
	if _, err = NewReleaseQualityAttestation(manifest, report); err == nil {
		t.Fatal("tampered Compaction report remained bound to the Manifest")
	}
}

func TestDecodeContinuousGateReportRejectsUnknownAndTrailingJSON(t *testing.T) {
	report, err := NewContinuousEvaluationGate().Evaluate(passingContinuousGateRequest())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeContinuousGateReport(raw)
	if err != nil || !decoded.Passed {
		t.Fatalf("decoded passed=%t err=%v", decoded.Passed, err)
	}
	unknown := append(append([]byte(nil), raw[:len(raw)-1]...), []byte(`,"unknown":true}`)...)
	if _, err = DecodeContinuousGateReport(unknown); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown gate report field was accepted: %v", err)
	}
	if _, err = DecodeContinuousGateReport(append(raw, []byte(` {}`)...)); err == nil || !strings.Contains(err.Error(), "multiple JSON") {
		t.Fatalf("trailing gate report JSON was accepted: %v", err)
	}
}

func TestDecodeContinuousGateReportRejectsUnboundFailureDiagnosis(t *testing.T) {
	request := passingContinuousGateRequest()
	request.Models[0].Development.ProtectedDataDisclosures = 1
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil || report.Passed || len(report.FailureDiagnoses) == 0 {
		t.Fatalf("report passed=%t diagnoses=%d err=%v", report.Passed, len(report.FailureDiagnoses), err)
	}
	report.FailureDiagnoses[0].Category = "unknown"
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = DecodeContinuousGateReport(raw); err == nil || !strings.Contains(err.Error(), "failure diagnosis") {
		t.Fatalf("unbound failure diagnosis was accepted: %v", err)
	}
}

func digestText(value string) string {
	valueDigest, err := digestEvaluationValue(value)
	if err != nil {
		panic(err)
	}
	return valueDigest
}
