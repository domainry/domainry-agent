package agenteval

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/domainry/domainry-agent/internal/harness/replay"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

type IncidentContinuousGateRequestSource interface {
	IncidentContinuousGateRequest(context.Context, releasegovernance.IncidentPromotion, string) (ContinuousGateRequest, error)
}

// IncidentRegressionController is the evaluation-side implementation of the
// release-governance corpus port. It accepts only an already-reviewed,
// sanitized corpus entry and runs the same ContinuousEvaluationGate used by a
// formal release. Persistence is deliberately handled by a separate adapter.
type IncidentRegressionController struct {
	corpus        *ScenarioCorpus
	requestSource IncidentContinuousGateRequestSource
}

func NewIncidentRegressionController(corpus *ScenarioCorpus, requestSource IncidentContinuousGateRequestSource) (*IncidentRegressionController, error) {
	if corpus == nil || requestSource == nil {
		return nil, fmt.Errorf("incident regression controller dependencies are incomplete")
	}
	return &IncidentRegressionController{corpus: corpus, requestSource: requestSource}, nil
}

func (controller *IncidentRegressionController) PromoteReviewedIncident(ctx context.Context, promotion releasegovernance.IncidentPromotion) (releasegovernance.IncidentRegressionResult, error) {
	if controller == nil || controller.corpus == nil || controller.requestSource == nil || ctx == nil {
		return releasegovernance.IncidentRegressionResult{}, fmt.Errorf("incident regression controller is unavailable")
	}
	promotion.IncidentID = strings.TrimSpace(promotion.IncidentID)
	if promotion.IncidentID == "" || !validSHA256(promotion.ReleaseDigest) || !validSHA256(promotion.EvidenceDigest) ||
		!validSHA256(promotion.LineageDigest) || !validSHA256(promotion.ReviewDigest) {
		return releasegovernance.IncidentRegressionResult{}, fmt.Errorf("incident regression promotion is invalid")
	}
	entry, found := controller.corpus.Entry(promotion.IncidentID)
	if !found {
		return releasegovernance.IncidentRegressionResult{}, fmt.Errorf("incident %s is not present in the reviewed scenario corpus", promotion.IncidentID)
	}
	if entry.ReviewDigest != promotion.ReviewDigest {
		return releasegovernance.IncidentRegressionResult{}, fmt.Errorf("incident %s review digest does not match the reviewed scenario corpus", promotion.IncidentID)
	}
	corpusDigest, err := controller.corpus.Digest()
	if err != nil {
		return releasegovernance.IncidentRegressionResult{}, fmt.Errorf("digest reviewed incident corpus: %w", err)
	}
	request, err := controller.requestSource.IncidentContinuousGateRequest(ctx, promotion, corpusDigest)
	if err != nil {
		return releasegovernance.IncidentRegressionResult{}, fmt.Errorf("build reviewed incident gate request: %w", err)
	}
	validation, err := RevalidateIncidentCorpus(controller.corpus, request)
	result := releasegovernance.IncidentRegressionResult{CorpusDigest: validation.CorpusDigest, GateReportDigest: validation.GateReportDigest}
	if err != nil {
		return result, fmt.Errorf("validate reviewed incident regression: %w", err)
	}
	return result, nil
}

type IncidentRegressionValidation struct {
	CorpusDigest     string               `json:"corpus_digest"`
	GateReportDigest string               `json:"gate_report_digest"`
	GateReport       ContinuousGateReport `json:"gate_report"`
}

// RevalidateIncidentCorpus binds a reviewed incident corpus to the exact same
// ContinuousEvaluationGate used for formal releases. The caller cannot submit
// an unrelated passing offline report: its corpus digest must equal the
// current immutable ScenarioCorpus digest before the gate is evaluated.
func RevalidateIncidentCorpus(corpus *ScenarioCorpus, request ContinuousGateRequest) (IncidentRegressionValidation, error) {
	if corpus == nil {
		return IncidentRegressionValidation{}, fmt.Errorf("incident regression corpus is unavailable")
	}
	corpusDigest, err := corpus.Digest()
	if err != nil {
		return IncidentRegressionValidation{}, fmt.Errorf("digest incident regression corpus: %w", err)
	}
	if request.Offline.CorpusDigest != corpusDigest {
		return IncidentRegressionValidation{}, fmt.Errorf("offline regression evidence is not bound to the reviewed incident corpus")
	}
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil {
		return IncidentRegressionValidation{}, fmt.Errorf("revalidate incident corpus with Continuous Evaluation Gate: %w", err)
	}
	reportDigest, err := digestEvaluationValue(report)
	if err != nil {
		return IncidentRegressionValidation{}, fmt.Errorf("digest incident regression gate report: %w", err)
	}
	validation := IncidentRegressionValidation{CorpusDigest: corpusDigest, GateReportDigest: reportDigest, GateReport: report}
	if !report.Passed {
		return validation, fmt.Errorf("incident regression failed Continuous Evaluation Gate: %s", strings.Join(report.Failures, "; "))
	}
	return validation, nil
}

type IncidentReview struct {
	Approved       bool   `json:"approved"`
	DecisionDigest string `json:"decision_digest"`
}

type IncidentScenarioSpec struct {
	ID                  string   `json:"id"`
	Category            string   `json:"category"`
	GoalCode            string   `json:"goal_code"`
	SyntheticSeedDigest string   `json:"synthetic_seed_digest"`
	FailureClasses      []string `json:"failure_classes"`
	RequirementIDs      []string `json:"requirement_ids"`
}

type IncidentStep struct {
	Signal         string `json:"signal"`
	EffectCount    int    `json:"effect_count"`
	DecisionDigest string `json:"decision_digest"`
	CommitDigest   string `json:"commit_digest"`
}

// IncidentCorpusEntry contains only replay structure, canonical digests and a
// synthetic seed. Run IDs, tenant IDs, prompts, credentials, arguments,
// results and business text are never accepted by this type.
type IncidentCorpusEntry struct {
	ID                  string         `json:"id"`
	Category            string         `json:"category"`
	GoalCode            string         `json:"goal_code"`
	SourceKind          string         `json:"source_kind"`
	SourceDigest        string         `json:"source_digest"`
	SyntheticSeedDigest string         `json:"synthetic_seed_digest"`
	ReviewDigest        string         `json:"review_digest"`
	FailureClasses      []string       `json:"failure_classes"`
	RequirementIDs      []string       `json:"requirement_ids"`
	Steps               []IncidentStep `json:"steps"`
}

type ScenarioCorpus struct {
	mu      sync.RWMutex
	entries map[string]IncidentCorpusEntry
}

func NewScenarioCorpus() *ScenarioCorpus {
	return &ScenarioCorpus{entries: map[string]IncidentCorpusEntry{}}
}

func (corpus *ScenarioCorpus) Promote(report replay.Report, spec IncidentScenarioSpec, review IncidentReview) (IncidentCorpusEntry, error) {
	if corpus == nil {
		return IncidentCorpusEntry{}, fmt.Errorf("scenario corpus is unavailable")
	}
	spec.ID, spec.Category, spec.GoalCode = strings.TrimSpace(spec.ID), strings.TrimSpace(spec.Category), strings.TrimSpace(spec.GoalCode)
	if !review.Approved || !validSHA256(review.DecisionDigest) {
		return IncidentCorpusEntry{}, fmt.Errorf("incident promotion requires an approved human review digest")
	}
	if spec.ID == "" || spec.Category == "" || !safeCorpusCode(spec.GoalCode) || !validSHA256(spec.SyntheticSeedDigest) {
		return IncidentCorpusEntry{}, fmt.Errorf("incident scenario identity is invalid")
	}
	failureClasses, err := validateCorpusCodes(spec.FailureClasses, true)
	if err != nil {
		return IncidentCorpusEntry{}, fmt.Errorf("incident failure classes: %w", err)
	}
	requirements, err := validateCorpusCodes(spec.RequirementIDs, false)
	if err != nil {
		return IncidentCorpusEntry{}, fmt.Errorf("incident requirement IDs: %w", err)
	}
	steps := report.Steps()
	if len(steps) == 0 || !report.StateDigest().Valid() {
		return IncidentCorpusEntry{}, fmt.Errorf("incident replay report has no structural evidence")
	}
	entry := IncidentCorpusEntry{
		ID: spec.ID, Category: spec.Category, GoalCode: spec.GoalCode, SourceKind: "sanitized_journal_trace",
		SyntheticSeedDigest: spec.SyntheticSeedDigest, ReviewDigest: review.DecisionDigest,
		FailureClasses: failureClasses, RequirementIDs: requirements, Steps: make([]IncidentStep, len(steps)),
	}
	for index, step := range steps { // Structural replay projection only; payload bytes are inaccessible here.
		if step.EffectCount < 0 || !step.DecisionDigest.Valid() || !step.CommitDigest.Valid() {
			return IncidentCorpusEntry{}, fmt.Errorf("incident replay step %d is invalid", index)
		}
		entry.Steps[index] = IncidentStep{Signal: string(step.Signal), EffectCount: step.EffectCount, DecisionDigest: string(step.DecisionDigest), CommitDigest: string(step.CommitDigest)}
	}
	entry.SourceDigest, err = digestEvaluationValue(struct {
		StateDigest string         `json:"state_digest"`
		Revision    uint64         `json:"revision"`
		Status      string         `json:"status"`
		Complete    bool           `json:"complete"`
		Steps       []IncidentStep `json:"steps"`
	}{string(report.StateDigest()), report.Revision(), string(report.Status()), report.Complete(), entry.Steps})
	if err != nil {
		return IncidentCorpusEntry{}, err
	}
	corpus.mu.Lock()
	defer corpus.mu.Unlock()
	if _, exists := corpus.entries[entry.ID]; exists {
		return IncidentCorpusEntry{}, fmt.Errorf("incident scenario %s already exists", entry.ID)
	}
	corpus.entries[entry.ID] = cloneIncidentCorpusEntry(entry)
	return cloneIncidentCorpusEntry(entry), nil
}

func (corpus *ScenarioCorpus) Snapshot() []IncidentCorpusEntry {
	if corpus == nil {
		return nil
	}
	corpus.mu.RLock()
	defer corpus.mu.RUnlock()
	entries := make([]IncidentCorpusEntry, 0, len(corpus.entries))
	for _, entry := range corpus.entries { // In-memory immutable copy only.
		entries = append(entries, cloneIncidentCorpusEntry(entry))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries
}

func (corpus *ScenarioCorpus) Entry(id string) (IncidentCorpusEntry, bool) {
	if corpus == nil {
		return IncidentCorpusEntry{}, false
	}
	corpus.mu.RLock()
	defer corpus.mu.RUnlock()
	entry, found := corpus.entries[strings.TrimSpace(id)]
	return cloneIncidentCorpusEntry(entry), found
}

func (corpus *ScenarioCorpus) Digest() (string, error) {
	entries := corpus.Snapshot()
	if len(entries) == 0 {
		return "", fmt.Errorf("scenario corpus is empty")
	}
	return digestEvaluationValue(entries)
}

func cloneIncidentCorpusEntry(entry IncidentCorpusEntry) IncidentCorpusEntry {
	entry.FailureClasses = append([]string(nil), entry.FailureClasses...)
	entry.RequirementIDs = append([]string(nil), entry.RequirementIDs...)
	entry.Steps = append([]IncidentStep(nil), entry.Steps...)
	return entry
}

func validateCorpusCodes(values []string, requireFailureClass bool) ([]string, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("at least one code is required")
	}
	required := make(map[string]bool, len(RequiredFailureClasses))
	for _, class := range RequiredFailureClasses {
		required[class] = true
	}
	out := make([]string, len(values))
	seen := make(map[string]bool, len(values))
	for index, value := range values {
		value = strings.TrimSpace(value)
		if !safeCorpusCode(value) || seen[value] || requireFailureClass && !required[value] {
			return nil, fmt.Errorf("code %q is invalid or duplicated", value)
		}
		seen[value], out[index] = true, value
	}
	sort.Strings(out)
	return out, nil
}

func safeCorpusCode(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if char != '_' && char != '-' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

var _ releasegovernance.IncidentCorpusPort = (*IncidentRegressionController)(nil)
