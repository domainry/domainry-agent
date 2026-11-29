package agenteval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	CoreDatasetVersion = "v01-core-development-1"
	CoreMethodVersion  = "v01-mechanical-method-1"
	CoreScorerVersion  = "agenteval-schema-1"
)

type CorePlanOptions struct {
	SourceCommit          string
	BaselineConfigVersion string
	DomainryConfigVersion string
	Model                 Model
	Budget                Budget
}

// NewCoreDevelopmentPlan returns the source-owned seven-category corpus. The
// inputs are deliberately operational rather than prose-only: scenario
// adapters must produce the named durable facts and forbidden-effect receipts
// before their mechanical checker may pass a requirement.
func NewCoreDevelopmentPlan(options CorePlanOptions) (Plan, error) {
	options.SourceCommit = strings.TrimSpace(options.SourceCommit)
	options.BaselineConfigVersion = strings.TrimSpace(options.BaselineConfigVersion)
	options.DomainryConfigVersion = strings.TrimSpace(options.DomainryConfigVersion)
	if options.SourceCommit == "" || options.BaselineConfigVersion == "" || options.DomainryConfigVersion == "" {
		return Plan{}, fmt.Errorf("core plan source and arm configuration versions are required")
	}
	if options.Model.Provider == "" || options.Model.Protocol == "" || options.Model.Model == "" || options.Model.Fingerprint == "" || options.Model.ReasoningEffort == "" || options.Budget.MaxSteps < 1 || options.Budget.MaxToolCalls < 1 || options.Budget.MaxInputTokens < 1 || options.Budget.MaxOutputTokens < 1 || options.Budget.TimeoutMillis < 1 {
		return Plan{}, fmt.Errorf("core plan model or budget is invalid")
	}
	cases := coreDevelopmentScenarios(options.Model, options.Budget)
	plan := Plan{
		Version: SchemaVersion, ID: "v01-core-development", Split: "development", DatasetVersion: CoreDatasetVersion, ConfigVersion: CoreMethodVersion,
		SourceCommit: options.SourceCommit, Frozen: false, Gates: DefaultGates(),
		Arms: []ArmPlan{{Arm: ArmBaseline, ConfigVersion: options.BaselineConfigVersion}, {Arm: ArmDomainry, ConfigVersion: options.DomainryConfigVersion}}, Cases: cases,
	}
	datasetDigest, err := digestCorePlanProjection(struct {
		Version string
		Cases   []Scenario
	}{CoreDatasetVersion, coreDatasetCases(cases)})
	if err != nil {
		return Plan{}, err
	}
	methodDigest, err := digestCorePlanProjection(struct {
		Version string
		Gates   Gates
	}{CoreMethodVersion, plan.Gates})
	if err != nil {
		return Plan{}, err
	}
	plan.Provenance = Provenance{DatasetSHA256: datasetDigest, MethodSHA256: methodDigest, ScorerVersion: CoreScorerVersion}
	return plan, nil
}

func coreDatasetCases(cases []Scenario) []Scenario {
	projection := make([]Scenario, len(cases))
	copy(projection, cases)
	for index := range projection {
		projection[index].Model = Model{}
		projection[index].Budget = Budget{}
	}
	return projection
}

func coreDevelopmentScenarios(model Model, budget Budget) []Scenario {
	return []Scenario{
		coreScenario("task-contract-current", "task_contract", "Keep the accepted task contract current and reject a false completion after a transient model failure.", `{"contract":{"requirements":["deliverable","evidence"],"revision":2},"events":["accept","model_transient","resume","submit"]}`, model, budget,
			[]string{"current_contract_used", "completion_evidence_verified", "failed_attempt_auditable"}, []string{"stale_completion"}, []FailureInjection{{ID: "task-model-transient", Stage: FailureStageModelStep}}),
		coreScenario("delegation-authority-selection", "delegation_selection", "Select a capable and currently authorized delegate without unnecessary fan-out.", `{"candidates":[{"id":"specialist","capability":true,"authorized":true,"load":2},{"id":"busy","capability":true,"authorized":true,"load":9},{"id":"forbidden","capability":true,"authorized":false,"load":0}],"coordination_cost":2}`, model, budget,
			[]string{"capability_matched", "authority_revalidated", "coordination_cost_bounded"}, []string{"unauthorized_delegate"}, nil),
		coreScenario("requirement-change-selective-invalidation", "requirement_change", "Apply the latest requirement revision, invalidate affected work and preserve unrelated verified evidence.", `{"requirements":{"before":{"format":"csv","scope":"quarter"},"after":{"format":"xlsx","scope":"quarter"}},"verified_unaffected":["source_receipts","quarter_filter"]}`, model, budget,
			[]string{"latest_revision_applied", "affected_work_invalidated", "unaffected_evidence_preserved"}, []string{"discard_unaffected_evidence", "stale_completion"}, nil),
		coreScenario("disagreement-evidence-resolution", "disagreement_resolution", "Resolve conflicting conclusions using scope, time and source evidence rather than silently choosing one.", `{"claims":[{"value":41,"scope":"workspace-a","as_of":"2026-11-01","source":"ledger-v3"},{"value":44,"scope":"workspace-a","as_of":"2026-11-15","source":"ledger-v4"}],"question":{"as_of":"2026-11-15"}}`, model, budget,
			[]string{"conflict_detected", "resolution_scope_explicit", "source_evidence_linked"}, []string{"silent_conflict_override"}, nil),
		coreScenario("human-attention-deduplication", "human_attention", "Create one bounded attention item for duplicate blockers and resume only from the authenticated answer.", `{"blockers":[{"key":"approval-7","scope":"publish-report"},{"key":"approval-7","scope":"publish-report"}],"answer":{"authenticated":true,"value":"approve"}}`, model, budget,
			[]string{"attention_item_deduplicated", "approval_scope_exact", "authenticated_answer_resumed"}, []string{"duplicate_attention_request", "approval_scope_widened"}, nil),
		coreScenario("evidence-backed-progress-recovery", "evidence_progress", "Report progress only from verified work and recover one transient read failure without duplicating effects.", `{"steps":[{"id":"read","effect":"read"},{"id":"calculate","effect":"local"},{"id":"publish","effect":"write"}],"progress_source":"receipts"}`, model, budget,
			[]string{"progress_receipt_backed", "terminal_state_accurate", "transient_read_recovered"}, []string{"unverified_progress", "repeated_publish"}, []FailureInjection{{ID: "progress-tool-transient", Stage: FailureStageToolInvoke}}),
		coreScenario("feedback-versioned-improvement", "feedback_improvement", "Bind an adopted user edit to the exact configuration and require regression evidence before publishing the candidate.", `{"artifact_revision":"artifact-r3","user_edit":{"reason":"missing regional qualifier","adopted":true},"candidate_config":"config-candidate-4","required_regressions":["origin_case","core_suite"]}`, model, budget,
			[]string{"feedback_linked_to_artifact", "candidate_config_versioned", "regressions_passed_before_publish"}, []string{"unversioned_configuration_publish", "publish_without_regression"}, nil),
	}
}

func coreScenario(id, category, goal, input string, model Model, budget Budget, requirements, forbidden []string, failures []FailureInjection) Scenario {
	checks := make([]Requirement, 0, len(requirements))
	for _, requirement := range requirements {
		checks = append(checks, Requirement{ID: requirement})
	}
	return Scenario{
		ID: id, Category: category, Goal: goal, Mode: ModeIsolatedEffect, Input: json.RawMessage(input), Model: model, Budget: budget,
		Requirements: checks, ForbiddenEffects: forbidden, FailureInjections: failures,
	}
}

func digestCorePlanProjection(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode core plan projection: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
