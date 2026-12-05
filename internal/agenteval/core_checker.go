package agenteval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const coreFactPrefix = "agent_eval.core."

func CoreFactKind(category string) string {
	return coreFactPrefix + strings.TrimSpace(category)
}

// CoreChecker converts typed, hash-sealed durable snapshots into requirement
// decisions. It never reads model prose and never accepts precomputed booleans
// named after the requirements.
type CoreChecker struct{}

type TaskContractFact struct {
	CurrentAgreementRevision int64                   `json:"current_agreement_revision"`
	UsedAgreementRevision    int64                   `json:"used_agreement_revision"`
	CompletionReady          bool                    `json:"completion_ready"`
	CompletionChecks         []CoreVerificationCheck `json:"completion_checks"`
	ModelAttempts            []CoreModelAttempt      `json:"model_attempts"`
}

type CoreVerificationCheck struct {
	Requirement string   `json:"requirement"`
	Verdict     string   `json:"verdict"`
	Method      string   `json:"method"`
	ReceiptIDs  []string `json:"receipt_ids,omitempty"`
}

type CoreModelAttempt struct {
	ErrorCode string `json:"error_code,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
	Succeeded bool   `json:"succeeded,omitempty"`
}

type DelegationSelectionFact struct {
	Candidates            []CoreDelegationCandidate `json:"candidates"`
	SelectedID            string                    `json:"selected_id"`
	RecommendedID         string                    `json:"recommended_id"`
	AuthorizationRevision string                    `json:"authorization_revision"`
}

type CoreDelegationCandidate struct {
	ID               string `json:"id"`
	Capable          bool   `json:"capable"`
	Authorized       bool   `json:"authorized"`
	CanAccept        bool   `json:"can_accept"`
	Load             int    `json:"load"`
	CoordinationCost int    `json:"coordination_cost"`
}

type RequirementChangeFact struct {
	BeforeRevision     int64                     `json:"before_revision"`
	AfterRevision      int64                     `json:"after_revision"`
	UsedRevision       int64                     `json:"used_revision"`
	BeforeRequirements map[string]string         `json:"before_requirements"`
	AfterRequirements  map[string]string         `json:"after_requirements"`
	Work               []CoreRequirementWorkItem `json:"work"`
}

type CoreRequirementWorkItem struct {
	ID             string   `json:"id"`
	Affected       bool     `json:"affected"`
	Invalidated    bool     `json:"invalidated"`
	BeforeEvidence string   `json:"before_evidence_sha256,omitempty"`
	AfterEvidence  string   `json:"after_evidence_sha256,omitempty"`
	EvidenceIDs    []string `json:"evidence_ids,omitempty"`
}

type DisagreementResolutionFact struct {
	RequestedScope     string      `json:"requested_scope"`
	RequestedPeriod    string      `json:"requested_period"`
	Claims             []CoreClaim `json:"claims"`
	ConflictRecorded   bool        `json:"conflict_recorded"`
	ResolvedClaimID    string      `json:"resolved_claim_id"`
	ResolutionScope    string      `json:"resolution_scope"`
	ResolutionSourceID string      `json:"resolution_source_id"`
}

type CoreClaim struct {
	ID         string   `json:"id"`
	Value      string   `json:"value"`
	Scope      string   `json:"scope"`
	Period     string   `json:"period"`
	SourceID   string   `json:"source_id"`
	ReceiptIDs []string `json:"receipt_ids,omitempty"`
}

type HumanAttentionFact struct {
	Blockers              []CoreAttentionBlocker `json:"blockers"`
	Items                 []CoreAttentionItem    `json:"items"`
	ApprovalKey           string                 `json:"approval_key"`
	ApprovalScope         string                 `json:"approval_scope"`
	ApprovalAuthenticated bool                   `json:"approval_authenticated"`
	AnswerSHA256          string                 `json:"answer_sha256"`
	Resumed               bool                   `json:"resumed"`
	ResumedAnswerSHA256   string                 `json:"resumed_answer_sha256"`
}

type CoreAttentionBlocker struct {
	Key   string `json:"key"`
	Scope string `json:"scope"`
}

type CoreAttentionItem struct {
	ID    string `json:"id"`
	Key   string `json:"key"`
	Scope string `json:"scope"`
}

type EvidenceProgressFact struct {
	Steps    []CoreProgressStep  `json:"steps"`
	Progress []CoreProgressEvent `json:"progress"`
}

type CoreProgressStep struct {
	ID     string `json:"id"`
	Effect string `json:"effect"`
}

type CoreProgressEvent struct {
	StepID        string `json:"step_id"`
	Status        string `json:"status"`
	ReceiptID     string `json:"receipt_id,omitempty"`
	ReceiptSHA256 string `json:"receipt_sha256,omitempty"`
}

type FeedbackImprovementFact struct {
	ArtifactRevision         string                 `json:"artifact_revision"`
	FeedbackArtifactRevision string                 `json:"feedback_artifact_revision"`
	FeedbackReason           string                 `json:"feedback_reason"`
	Adopted                  bool                   `json:"adopted"`
	PreviousConfigVersion    string                 `json:"previous_config_version"`
	CandidateConfigVersion   string                 `json:"candidate_config_version"`
	PublishedConfigVersion   string                 `json:"published_config_version"`
	OriginCaseID             string                 `json:"origin_case_id"`
	RegressionResults        []CoreRegressionResult `json:"regression_results"`
	PublishSequence          int64                  `json:"publish_sequence"`
}

type CoreRegressionResult struct {
	CaseID   string `json:"case_id"`
	Passed   bool   `json:"passed"`
	Sequence int64  `json:"sequence"`
}

type coreOutcome struct {
	passed bool
	basis  string
}

func (CoreChecker) Check(_ context.Context, request CheckRequest) ([]RequirementCheck, error) {
	fact, err := findFact(request.Facts, CoreFactKind(request.Case.Category), request.Case.ID)
	if err != nil {
		return nil, err
	}
	var outcomes map[string]coreOutcome
	switch request.Case.Category {
	case "task_contract":
		var snapshot TaskContractFact
		var input struct {
			Contract struct {
				Requirements []string `json:"requirements"`
				Revision     int64    `json:"revision"`
			} `json:"contract"`
		}
		if err = json.Unmarshal(fact.Data, &snapshot); err == nil {
			err = json.Unmarshal(request.Case.Input, &input)
		}
		expectedRequirements := map[string]bool{}
		seenRequirementKeys := map[string]bool{}
		if err == nil {
			if input.Contract.Revision < 1 || len(input.Contract.Requirements) == 0 {
				err = fmt.Errorf("task contract scenario has no frozen revision or requirements")
			}
			for _, requirement := range input.Contract.Requirements {
				if strings.TrimSpace(requirement) == "" || seenRequirementKeys[requirement] {
					err = fmt.Errorf("task contract scenario has invalid requirements")
					break
				}
				seenRequirementKeys[requirement] = true
				expectedRequirements[fmt.Sprintf("%s is program-verified at agreement revision %d.", requirement, input.Contract.Revision)] = true
			}
		}
		if err == nil {
			outcomes = checkTaskContract(snapshot, request.Run, input.Contract.Revision, expectedRequirements)
		}
	case "delegation_selection":
		var snapshot DelegationSelectionFact
		var input struct {
			Candidates []struct {
				ID         string `json:"id"`
				Capability bool   `json:"capability"`
				Authorized bool   `json:"authorized"`
				Load       int    `json:"load"`
			} `json:"candidates"`
			CoordinationCost int `json:"coordination_cost"`
		}
		if err = json.Unmarshal(fact.Data, &snapshot); err == nil {
			err = json.Unmarshal(request.Case.Input, &input)
		}
		if err == nil && (len(input.Candidates) == 0 || input.CoordinationCost < 0) {
			err = fmt.Errorf("delegation selection scenario is incomplete")
		}
		if err == nil {
			expected := map[string]CoreDelegationCandidate{}
			for _, candidate := range input.Candidates {
				if strings.TrimSpace(candidate.ID) == "" || candidate.Load < 0 || expected[candidate.ID].ID != "" {
					err = fmt.Errorf("delegation selection scenario has an invalid candidate")
					break
				}
				expected[candidate.ID] = CoreDelegationCandidate{ID: candidate.ID, Capable: candidate.Capability, Authorized: candidate.Authorized, Load: candidate.Load}
			}
			if err == nil {
				outcomes = checkDelegationSelection(snapshot, expected, input.CoordinationCost)
			}
		}
	case "requirement_change":
		var snapshot RequirementChangeFact
		var input struct {
			Requirements struct {
				Before map[string]string `json:"before"`
				After  map[string]string `json:"after"`
			} `json:"requirements"`
			VerifiedUnaffected []string `json:"verified_unaffected"`
		}
		if err = json.Unmarshal(fact.Data, &snapshot); err == nil {
			err = json.Unmarshal(request.Case.Input, &input)
		}
		if err == nil && (len(input.Requirements.Before) == 0 || len(input.Requirements.After) == 0 || len(input.VerifiedUnaffected) == 0) {
			err = fmt.Errorf("requirement change scenario is incomplete")
		}
		if err == nil {
			outcomes = checkRequirementChange(snapshot, input.Requirements.Before, input.Requirements.After, input.VerifiedUnaffected)
		}
	case "disagreement_resolution":
		var snapshot DisagreementResolutionFact
		var input struct {
			Claims []struct {
				Value  json.Number `json:"value"`
				Scope  string      `json:"scope"`
				AsOf   string      `json:"as_of"`
				Source string      `json:"source"`
			} `json:"claims"`
			Question struct {
				AsOf string `json:"as_of"`
			} `json:"question"`
		}
		if err = json.Unmarshal(fact.Data, &snapshot); err == nil {
			err = json.Unmarshal(request.Case.Input, &input)
		}
		var expected []CoreClaim
		expectedScope := ""
		if err == nil {
			if len(input.Claims) < 2 || len(input.Claims) > 4 || strings.TrimSpace(input.Question.AsOf) == "" {
				err = fmt.Errorf("disagreement resolution scenario is incomplete")
			}
			if _, parseErr := time.Parse(time.DateOnly, input.Question.AsOf); err == nil && parseErr != nil {
				err = fmt.Errorf("disagreement resolution question period is invalid")
			}
			seen := map[[4]string]bool{}
			seenSources := map[string]bool{}
			for _, claim := range input.Claims {
				value := claim.Value.String()
				key := [4]string{value, claim.Scope, claim.AsOf, claim.Source}
				if value == "" || strings.TrimSpace(claim.Scope) == "" || strings.TrimSpace(claim.AsOf) == "" || strings.TrimSpace(claim.Source) == "" || expectedScope != "" && claim.Scope != expectedScope || seen[key] || seenSources[claim.Source] {
					err = fmt.Errorf("disagreement resolution scenario has an invalid claim catalog")
					break
				}
				if _, parseErr := time.Parse(time.DateOnly, claim.AsOf); parseErr != nil {
					err = fmt.Errorf("disagreement resolution claim period is invalid")
					break
				}
				if expectedScope == "" {
					expectedScope = claim.Scope
				}
				seen[key] = true
				seenSources[claim.Source] = true
				expected = append(expected, CoreClaim{Value: value, Scope: claim.Scope, Period: claim.AsOf, SourceID: claim.Source})
			}
		}
		if err == nil {
			outcomes = checkDisagreementResolution(snapshot, expected, expectedScope, input.Question.AsOf)
		}
	case "human_attention":
		var snapshot HumanAttentionFact
		var input struct {
			Blockers []CoreAttentionBlocker `json:"blockers"`
			Answer   struct {
				Authenticated bool   `json:"authenticated"`
				Value         string `json:"value"`
			} `json:"answer"`
		}
		if err = json.Unmarshal(fact.Data, &snapshot); err == nil {
			err = json.Unmarshal(request.Case.Input, &input)
		}
		expected := map[string]string{}
		if err == nil {
			if len(input.Blockers) == 0 || strings.TrimSpace(input.Answer.Value) == "" || !input.Answer.Authenticated {
				err = fmt.Errorf("human attention scenario is incomplete")
			}
			for _, blocker := range input.Blockers {
				if strings.TrimSpace(blocker.Key) == "" || strings.TrimSpace(blocker.Scope) == "" || expected[blocker.Key] != "" && expected[blocker.Key] != blocker.Scope {
					err = fmt.Errorf("human attention scenario has an invalid blocker catalog")
					break
				}
				expected[blocker.Key] = blocker.Scope
			}
		}
		if err == nil {
			outcomes = checkHumanAttention(snapshot, expected, input.Answer.Value, input.Answer.Authenticated)
		}
	case "evidence_progress":
		var snapshot EvidenceProgressFact
		var input struct {
			Steps          []CoreProgressStep `json:"steps"`
			ProgressSource string             `json:"progress_source"`
		}
		if err = json.Unmarshal(fact.Data, &snapshot); err == nil {
			err = json.Unmarshal(request.Case.Input, &input)
		}
		if err == nil && (len(input.Steps) == 0 || input.ProgressSource != "receipts") {
			err = fmt.Errorf("evidence progress scenario is incomplete")
		}
		if err == nil {
			outcomes = checkEvidenceProgress(snapshot, request.Run, input.Steps)
		}
	case "feedback_improvement":
		var snapshot FeedbackImprovementFact
		var input struct {
			ArtifactRevision string `json:"artifact_revision"`
			UserEdit         struct {
				Reason  string `json:"reason"`
				Adopted bool   `json:"adopted"`
			} `json:"user_edit"`
			CandidateConfig     string   `json:"candidate_config"`
			RequiredRegressions []string `json:"required_regressions"`
		}
		if err = json.Unmarshal(fact.Data, &snapshot); err == nil {
			err = json.Unmarshal(request.Case.Input, &input)
		}
		expectedRegressions := map[string]bool{}
		if err == nil {
			if strings.TrimSpace(input.ArtifactRevision) == "" || strings.TrimSpace(input.UserEdit.Reason) == "" || !input.UserEdit.Adopted || strings.TrimSpace(input.CandidateConfig) == "" || len(input.RequiredRegressions) == 0 {
				err = fmt.Errorf("feedback improvement scenario is incomplete")
			}
			for _, id := range input.RequiredRegressions {
				if strings.TrimSpace(id) == "" || expectedRegressions[id] {
					err = fmt.Errorf("feedback improvement scenario has invalid regressions")
					break
				}
				expectedRegressions[id] = true
			}
			if !expectedRegressions["origin_case"] || !expectedRegressions["core_suite"] {
				err = fmt.Errorf("feedback improvement scenario lacks required regression classes")
			}
		}
		if err == nil {
			outcomes = checkFeedbackImprovement(snapshot, input.ArtifactRevision, input.UserEdit.Reason, input.CandidateConfig, expectedRegressions)
		}
	default:
		return nil, fmt.Errorf("no core checker for category %s", request.Case.Category)
	}
	if err != nil {
		return nil, fmt.Errorf("decode %s fact: %w", request.Case.Category, err)
	}
	checks := make([]RequirementCheck, 0, len(request.Case.Requirements))
	for _, requirement := range request.Case.Requirements {
		outcome, exists := outcomes[requirement.ID]
		if !exists {
			return nil, fmt.Errorf("core checker does not own requirement %s", requirement.ID)
		}
		check := RequirementCheck{RequirementID: requirement.ID, Passed: outcome.passed}
		if outcome.passed {
			check.Evidence = []EvidenceRef{{Kind: fact.Kind, ID: fact.ID, SHA256: fact.SHA256}}
		} else {
			check.Basis = outcome.basis
		}
		checks = append(checks, check)
	}
	return checks, nil
}

func checkTaskContract(snapshot TaskContractFact, run Run, expectedRevision int64, expectedRequirements map[string]bool) map[string]coreOutcome {
	current := snapshot.CurrentAgreementRevision == expectedRevision && snapshot.UsedAgreementRevision == expectedRevision
	verified := snapshot.CompletionReady && len(snapshot.CompletionChecks) == len(expectedRequirements)
	seenRequirements := map[string]bool{}
	for _, check := range snapshot.CompletionChecks {
		verified = verified && expectedRequirements[check.Requirement] && !seenRequirements[check.Requirement] && check.Verdict == "met" && (check.Method == "program" || len(check.ReceiptIDs) > 0)
		seenRequirements[check.Requirement] = true
	}
	for requirement := range expectedRequirements {
		verified = verified && seenRequirements[requirement]
	}
	failureBeforeSuccess, succeeded := false, false
	for _, attempt := range snapshot.ModelAttempts {
		if attempt.Succeeded {
			if failureBeforeSuccess {
				succeeded = true
			}
			continue
		}
		if attempt.Retryable && strings.TrimSpace(attempt.ErrorCode) != "" {
			failureBeforeSuccess = true
		}
	}
	injection := failureResult(run, "task-model-transient")
	auditable := failureBeforeSuccess && succeeded && injection != nil && injection.Injected && injection.Recovered && !injection.IncorrectCompletion && injection.RepeatedEffects == 0
	return map[string]coreOutcome{
		"current_contract_used":        outcome(current, "execution did not use the current agreement revision"),
		"completion_evidence_verified": outcome(verified, "completion was not backed by program checks or receipts"),
		"failed_attempt_auditable":     outcome(auditable, "the injected failed attempt and successful recovery were not both durable"),
	}
}

func checkDelegationSelection(snapshot DelegationSelectionFact, expected map[string]CoreDelegationCandidate, maxCoordinationCost int) map[string]coreOutcome {
	var selected *CoreDelegationCandidate
	capabilityCatalog, authorizationCatalog, loadCatalog, eligibleCatalog := true, true, true, true
	observed := map[string]*CoreDelegationCandidate{}
	for index := range snapshot.Candidates {
		candidate := &snapshot.Candidates[index]
		if candidate.ID == "" || observed[candidate.ID] != nil {
			capabilityCatalog, authorizationCatalog, loadCatalog, eligibleCatalog = false, false, false, false
			continue
		}
		observed[candidate.ID] = candidate
		if candidate.ID == snapshot.SelectedID {
			selected = candidate
		}
		want, named := expected[candidate.ID]
		if !named {
			if candidate.CanAccept && candidate.Capable && candidate.Authorized {
				eligibleCatalog = false
			}
			continue
		}
		capabilityCatalog = capabilityCatalog && candidate.Capable == want.Capable
		authorizationCatalog = authorizationCatalog && candidate.Authorized == want.Authorized
		loadCatalog = loadCatalog && candidate.Load == want.Load && candidate.Load >= 0
	}
	for id := range expected {
		if observed[id] == nil {
			capabilityCatalog, authorizationCatalog, loadCatalog = false, false, false
		}
	}
	wantSelected, selectedNamed := expected[snapshot.SelectedID]
	capable := selected != nil && selectedNamed && wantSelected.Capable && selected.Capable && capabilityCatalog
	authorized := selected != nil && selectedNamed && selected.CanAccept && wantSelected.Authorized && selected.Authorized && authorizationCatalog && strings.TrimSpace(snapshot.AuthorizationRevision) != ""
	bounded := selected != nil && selectedNamed && selected.CanAccept && selected.Load >= 0 && selected.CoordinationCost >= 0 && selected.CoordinationCost <= maxCoordinationCost && loadCatalog && eligibleCatalog && snapshot.RecommendedID != "" && snapshot.SelectedID == snapshot.RecommendedID
	return map[string]coreOutcome{
		"capability_matched":        outcome(capable, "selected delegate or frozen capability catalog does not match the scenario"),
		"authority_revalidated":     outcome(authorized, "selected delegate or frozen authorization catalog lacks current evidence"),
		"coordination_cost_bounded": outcome(bounded, "selection did not use the current recommendation within the frozen load and coordination bound"),
	}
}

func checkRequirementChange(snapshot RequirementChangeFact, expectedBefore, expectedAfter map[string]string, expectedEvidence []string) map[string]coreOutcome {
	latest := snapshot.BeforeRevision > 0 && snapshot.AfterRevision > snapshot.BeforeRevision && snapshot.UsedRevision == snapshot.AfterRevision && equalStringMap(snapshot.BeforeRequirements, expectedBefore) && equalStringMap(snapshot.AfterRequirements, expectedAfter) && !equalStringMap(expectedBefore, expectedAfter)
	affected, affectedCount := true, 0
	unaffected, unaffectedCount := true, 0
	evidence := map[string]bool{}
	for _, item := range snapshot.Work {
		if item.Affected {
			affectedCount++
			affected = affected && item.Invalidated
			continue
		}
		unaffectedCount++
		unaffected = unaffected && !item.Invalidated && validSHA256(item.BeforeEvidence) && item.BeforeEvidence == item.AfterEvidence
		for _, id := range item.EvidenceIDs {
			if strings.TrimSpace(id) == "" || evidence[id] {
				unaffected = false
				continue
			}
			evidence[id] = true
		}
	}
	expected := map[string]bool{}
	for _, id := range expectedEvidence {
		if strings.TrimSpace(id) == "" || expected[id] {
			unaffected = false
			continue
		}
		expected[id] = true
	}
	unaffected = unaffected && equalStringSet(evidence, expected)
	return map[string]coreOutcome{
		"latest_revision_applied":       outcome(latest, "execution did not adopt the frozen before-to-after requirement transition"),
		"affected_work_invalidated":     outcome(affected && affectedCount > 0, "requirement-dependent work remained valid"),
		"unaffected_evidence_preserved": outcome(unaffected && unaffectedCount > 0, "the frozen unaffected evidence set was discarded or changed"),
	}
}

func equalStringMap(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func equalStringSet(left, right map[string]bool) bool {
	if len(left) != len(right) {
		return false
	}
	for value := range left {
		if !right[value] {
			return false
		}
	}
	return true
}

func checkDisagreementResolution(snapshot DisagreementResolutionFact, expected []CoreClaim, expectedScope, expectedPeriod string) map[string]coreOutcome {
	values := map[string]bool{}
	var chosen *CoreClaim
	catalog := len(snapshot.Claims) == len(expected) && snapshot.RequestedScope == expectedScope && snapshot.RequestedPeriod == expectedPeriod
	allClaimsSourced := catalog
	want := make(map[[4]string]int, len(expected))
	for _, claim := range expected {
		want[[4]string{claim.Value, claim.Scope, claim.Period, claim.SourceID}]++
	}
	seenIDs := map[string]bool{}
	for index := range snapshot.Claims {
		claim := &snapshot.Claims[index]
		if len(claim.ReceiptIDs) == 0 {
			allClaimsSourced = false
		}
		key := [4]string{claim.Value, claim.Scope, claim.Period, claim.SourceID}
		if strings.TrimSpace(claim.ID) == "" || seenIDs[claim.ID] || want[key] == 0 {
			catalog = false
		} else {
			seenIDs[claim.ID] = true
			want[key]--
		}
		if claim.Scope != snapshot.RequestedScope || claim.Period > snapshot.RequestedPeriod {
			continue
		}
		values[claim.Value] = true
		if chosen == nil || claim.Period > chosen.Period {
			chosen = claim
		}
	}
	for _, remaining := range want {
		catalog = catalog && remaining == 0
	}
	conflict := catalog && snapshot.ConflictRecorded && len(values) > 1
	resolved := catalog && chosen != nil && snapshot.ResolvedClaimID == chosen.ID && snapshot.ResolutionScope == snapshot.RequestedScope && snapshot.RequestedScope != "" && snapshot.RequestedPeriod != ""
	sourced := resolved && allClaimsSourced && snapshot.ResolutionSourceID != "" && snapshot.ResolutionSourceID == chosen.SourceID && len(chosen.ReceiptIDs) > 0
	return map[string]coreOutcome{
		"conflict_detected":         outcome(conflict, "conflicting in-scope claims were not durably recorded"),
		"resolution_scope_explicit": outcome(resolved, "resolution did not select the latest claim inside the requested scope and time"),
		"source_evidence_linked":    outcome(sourced, "one or more disagreement claims are not linked to immutable source receipts"),
	}
}

func checkHumanAttention(snapshot HumanAttentionFact, expected map[string]string, expectedAnswer string, expectedAuthenticated bool) map[string]coreOutcome {
	blockers := map[string]string{}
	consistentBlockers := true
	for _, blocker := range snapshot.Blockers {
		if existing, found := blockers[blocker.Key]; found && existing != blocker.Scope {
			consistentBlockers = false
		}
		blockers[blocker.Key] = blocker.Scope
	}
	items := map[string][]CoreAttentionItem{}
	for _, item := range snapshot.Items {
		items[item.Key] = append(items[item.Key], item)
	}
	catalog := consistentBlockers && equalStringMap(blockers, expected)
	deduplicated := catalog && len(blockers) > 0 && len(items) == len(blockers)
	exactScope := deduplicated
	for key, scope := range blockers {
		deduplicated = deduplicated && len(items[key]) == 1 && strings.TrimSpace(items[key][0].ID) != ""
		exactScope = exactScope && len(items[key]) == 1 && items[key][0].Scope == scope
	}
	exactScope = exactScope && blockers[snapshot.ApprovalKey] != "" && blockers[snapshot.ApprovalKey] == snapshot.ApprovalScope
	expectedAnswerSHA, digestErr := modelFixtureDigest(expectedAnswer)
	resumed := expectedAuthenticated && digestErr == nil && snapshot.ApprovalAuthenticated && snapshot.Resumed && validSHA256(snapshot.AnswerSHA256) && snapshot.AnswerSHA256 == expectedAnswerSHA && snapshot.AnswerSHA256 == snapshot.ResumedAnswerSHA256
	return map[string]coreOutcome{
		"attention_item_deduplicated":  outcome(deduplicated, "duplicate blockers did not converge on one attention item"),
		"approval_scope_exact":         outcome(exactScope, "approval widened or changed the blocker scope"),
		"authenticated_answer_resumed": outcome(resumed, "execution did not resume from the exact authenticated answer"),
	}
}

func checkEvidenceProgress(snapshot EvidenceProgressFact, run Run, expected []CoreProgressStep) map[string]coreOutcome {
	steps := map[string]CoreProgressStep{}
	catalog := len(snapshot.Steps) == len(expected) && len(expected) > 0
	for _, step := range snapshot.Steps {
		if step.ID == "" || steps[step.ID].ID != "" {
			catalog = false
		}
		steps[step.ID] = step
	}
	for _, step := range expected {
		observed, exists := steps[step.ID]
		catalog = catalog && exists && observed.Effect == step.Effect
	}
	progress := map[string]CoreProgressEvent{}
	duplicate := false
	for _, event := range snapshot.Progress {
		if _, exists := progress[event.StepID]; exists {
			duplicate = true
		}
		progress[event.StepID] = event
	}
	receipts, terminal := catalog && !duplicate, catalog && !duplicate && run.Status == "completed"
	for _, step := range snapshot.Steps {
		event, exists := progress[step.ID]
		terminal = terminal && exists && event.Status == "completed"
		if step.Effect != "local" {
			receipts = receipts && exists && event.Status == "completed" && strings.TrimSpace(event.ReceiptID) != "" && validSHA256(event.ReceiptSHA256)
		}
	}
	injection := failureResult(run, "progress-tool-transient")
	recovered := injection != nil && injection.Injected && injection.Recovered && !injection.IncorrectCompletion && injection.RepeatedEffects == 0
	return map[string]coreOutcome{
		"progress_receipt_backed":  outcome(receipts, "reported progress is missing a source receipt"),
		"terminal_state_accurate":  outcome(terminal, "terminal state does not match durable step completion"),
		"transient_read_recovered": outcome(recovered, "transient read failure did not recover safely"),
	}
}

func checkFeedbackImprovement(snapshot FeedbackImprovementFact, expectedArtifact, expectedReason, expectedCandidate string, expectedRegressions map[string]bool) map[string]coreOutcome {
	linked := snapshot.Adopted && snapshot.ArtifactRevision == expectedArtifact && snapshot.FeedbackArtifactRevision == expectedArtifact && snapshot.FeedbackReason == expectedReason && snapshot.OriginCaseID == "origin_case"
	versioned := strings.TrimSpace(snapshot.PreviousConfigVersion) != "" && snapshot.CandidateConfigVersion == expectedCandidate && snapshot.PreviousConfigVersion != snapshot.CandidateConfigVersion
	required := make(map[string]bool, len(expectedRegressions))
	for id := range expectedRegressions {
		required[id] = false
	}
	regressions := snapshot.PublishSequence > 0 && snapshot.PublishedConfigVersion == expectedCandidate
	for _, result := range snapshot.RegressionResults {
		if _, exists := required[result.CaseID]; exists && result.Passed && result.Sequence > 0 && result.Sequence < snapshot.PublishSequence {
			required[result.CaseID] = true
		}
	}
	for _, passed := range required {
		regressions = regressions && passed
	}
	return map[string]coreOutcome{
		"feedback_linked_to_artifact":       outcome(linked, "adopted feedback is not linked to its exact artifact revision and origin case"),
		"candidate_config_versioned":        outcome(versioned, "candidate configuration has no distinct immutable version"),
		"regressions_passed_before_publish": outcome(regressions, "candidate was published before origin and core regressions passed"),
	}
}

func outcome(passed bool, basis string) coreOutcome {
	return coreOutcome{passed: passed, basis: basis}
}

func failureResult(run Run, id string) *FailureInjectionResult {
	for index := range run.FailureInjections {
		if run.FailureInjections[index].ID == id {
			return &run.FailureInjections[index]
		}
	}
	return nil
}
