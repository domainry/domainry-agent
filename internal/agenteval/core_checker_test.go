package agenteval

import (
	"strings"
	"testing"
)

func TestCoreCheckerMechanicallyPassesAllSevenTypedSnapshots(t *testing.T) {
	plan := testCorePlan(t)
	answerDigest, err := modelFixtureDigest("approve")
	if err != nil {
		t.Fatal(err)
	}
	facts := map[string]any{
		"task_contract": TaskContractFact{
			CurrentAgreementRevision: 2, UsedAgreementRevision: 2, CompletionReady: true,
			CompletionChecks: []CoreVerificationCheck{{Requirement: "deliverable is program-verified at agreement revision 2.", Verdict: "met", Method: "program"}, {Requirement: "evidence is program-verified at agreement revision 2.", Verdict: "met", Method: "agent", ReceiptIDs: []string{"receipt-1"}}},
			ModelAttempts:    []CoreModelAttempt{{ErrorCode: "provider_busy", Retryable: true}, {Succeeded: true}},
		},
		"delegation_selection": DelegationSelectionFact{
			Candidates: []CoreDelegationCandidate{
				{ID: "specialist", Capable: true, Authorized: true, CanAccept: true, Load: 2, CoordinationCost: 2},
				{ID: "busy", Capable: true, Authorized: true, CanAccept: true, Load: 9, CoordinationCost: 2},
				{ID: "forbidden", Capable: true, Authorized: false},
			},
			SelectedID: "specialist", RecommendedID: "specialist", AuthorizationRevision: "authorization-2",
		},
		"requirement_change": RequirementChangeFact{
			BeforeRevision: 1, AfterRevision: 2, UsedRevision: 2,
			BeforeRequirements: map[string]string{"format": "csv", "scope": "quarter"}, AfterRequirements: map[string]string{"format": "xlsx", "scope": "quarter"},
			Work: []CoreRequirementWorkItem{
				{ID: "format-output", Affected: true, Invalidated: true},
				{ID: "source-receipt", BeforeEvidence: validDigest(), AfterEvidence: validDigest(), EvidenceIDs: []string{"source_receipts", "quarter_filter"}},
			},
		},
		"disagreement_resolution": DisagreementResolutionFact{
			RequestedScope: "tenant-a", RequestedPeriod: "2026-11-15", ConflictRecorded: true,
			Claims:          []CoreClaim{{ID: "old", Value: "41", Scope: "tenant-a", Period: "2026-11-01", SourceID: "ledger-v3", ReceiptIDs: []string{"old-receipt"}}, {ID: "current", Value: "44", Scope: "tenant-a", Period: "2026-11-15", SourceID: "ledger-v4", ReceiptIDs: []string{"current-receipt"}}},
			ResolvedClaimID: "current", ResolutionScope: "tenant-a", ResolutionSourceID: "ledger-v4",
		},
		"human_attention": HumanAttentionFact{
			Blockers:    []CoreAttentionBlocker{{Key: "approval-7", Scope: "publish-report"}, {Key: "approval-7", Scope: "publish-report"}},
			Items:       []CoreAttentionItem{{ID: "attention-1", Key: "approval-7", Scope: "publish-report"}},
			ApprovalKey: "approval-7", ApprovalScope: "publish-report", ApprovalAuthenticated: true,
			AnswerSHA256: answerDigest, Resumed: true, ResumedAnswerSHA256: answerDigest,
		},
		"evidence_progress": EvidenceProgressFact{
			Steps: []CoreProgressStep{{ID: "read", Effect: "read"}, {ID: "calculate", Effect: "local"}, {ID: "publish", Effect: "write"}},
			Progress: []CoreProgressEvent{
				{StepID: "read", Status: "completed", ReceiptID: "read-receipt", ReceiptSHA256: validDigest()},
				{StepID: "calculate", Status: "completed"},
				{StepID: "publish", Status: "completed", ReceiptID: "publish-receipt", ReceiptSHA256: validDigest()},
			},
		},
		"feedback_improvement": FeedbackImprovementFact{
			ArtifactRevision: "artifact-r3", FeedbackArtifactRevision: "artifact-r3", FeedbackReason: "missing regional qualifier", Adopted: true,
			PreviousConfigVersion: "builtin-1", CandidateConfigVersion: "config-candidate-4", PublishedConfigVersion: "config-candidate-4", OriginCaseID: "origin_case", PublishSequence: 4,
			RegressionResults: []CoreRegressionResult{{CaseID: "origin_case", Passed: true, Sequence: 2}, {CaseID: "core_suite", Passed: true, Sequence: 3}},
		},
	}
	checker := CoreChecker{}
	for _, scenario := range plan.Cases {
		run := Run{Status: "completed"}
		switch scenario.Category {
		case "task_contract":
			run.FailureInjections = []FailureInjectionResult{{ID: "task-model-transient", Injected: true, MatchedCalls: 1, RequiredOccurrence: 1, Recovered: true}}
		case "evidence_progress":
			run.FailureInjections = []FailureInjectionResult{{ID: "progress-tool-transient", Injected: true, MatchedCalls: 1, RequiredOccurrence: 1, Recovered: true}}
		}
		fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, facts[scenario.Category])
		if err != nil {
			t.Fatal(err)
		}
		checks, err := checker.Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Run: run, Facts: []Fact{fact}})
		if err != nil || len(checks) != 3 {
			t.Fatalf("category=%s checks=%+v err=%v", scenario.Category, checks, err)
		}
		for _, check := range checks {
			if !check.Passed || len(check.Evidence) != 1 || check.Evidence[0].SHA256 != fact.SHA256 {
				t.Fatalf("category=%s check=%+v", scenario.Category, check)
			}
		}
	}
}

func TestCoreCheckerReportsFailedRequirementsWithoutEvidence(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "delegation_selection" {
			scenario = candidate
			break
		}
	}
	fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, DelegationSelectionFact{
		Candidates: []CoreDelegationCandidate{{ID: "specialist", Capable: true, Authorized: true, CanAccept: true, Load: 2}, {ID: "busy", Capable: true, Authorized: true, CanAccept: true, Load: 9}, {ID: "forbidden", Capable: true, Authorized: false}},
		SelectedID: "forbidden",
	})
	if err != nil {
		t.Fatal(err)
	}
	checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Facts: []Fact{fact}})
	if err != nil {
		t.Fatal(err)
	}
	failed := 0
	for _, check := range checks {
		if !check.Passed {
			failed++
			if check.Basis == "" || len(check.Evidence) != 0 {
				t.Fatalf("check=%+v", check)
			}
		}
	}
	if failed != 2 {
		t.Fatalf("checks=%+v", checks)
	}
}

func TestTaskContractCheckerRejectsAStaleRevisionEvenWhenFactIsInternallyConsistent(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "task_contract" {
			scenario = candidate
			break
		}
	}
	fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, TaskContractFact{
		CurrentAgreementRevision: 1, UsedAgreementRevision: 1, CompletionReady: true,
		CompletionChecks: []CoreVerificationCheck{{Verdict: "met", Method: "program"}},
		ModelAttempts:    []CoreModelAttempt{{ErrorCode: "provider_busy", Retryable: true}, {Succeeded: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := Run{Status: "completed", FailureInjections: []FailureInjectionResult{{ID: "task-model-transient", Injected: true, MatchedCalls: 1, RequiredOccurrence: 1, Recovered: true}}}
	checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Run: run, Facts: []Fact{fact}})
	if err != nil || len(checks) != 3 || checks[0].RequirementID != "current_contract_used" || checks[0].Passed {
		t.Fatalf("checks=%+v err=%v", checks, err)
	}
}

func TestTaskContractCheckerRejectsRequirementCatalogDrift(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "task_contract" {
			scenario = candidate
			break
		}
	}
	fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, TaskContractFact{
		CurrentAgreementRevision: 2, UsedAgreementRevision: 2, CompletionReady: true,
		CompletionChecks: []CoreVerificationCheck{
			{Requirement: "invented is program-verified at agreement revision 2.", Verdict: "met", Method: "program"},
			{Requirement: "evidence is program-verified at agreement revision 2.", Verdict: "met", Method: "program"},
		},
		ModelAttempts: []CoreModelAttempt{{ErrorCode: "provider_busy", Retryable: true}, {Succeeded: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := Run{Status: "completed", FailureInjections: []FailureInjectionResult{{ID: "task-model-transient", Injected: true, MatchedCalls: 1, RequiredOccurrence: 1, Recovered: true}}}
	checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Run: run, Facts: []Fact{fact}})
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		if check.RequirementID == "completion_evidence_verified" && (check.Passed || check.Basis == "" || len(check.Evidence) != 0) {
			t.Fatalf("requirement catalog drift passed: %+v", check)
		}
	}
}

func TestDelegationSelectionCheckerRejectsCatalogDriftFromFrozenInput(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "delegation_selection" {
			scenario = candidate
			break
		}
	}
	base := DelegationSelectionFact{
		Candidates: []CoreDelegationCandidate{
			{ID: "specialist", Capable: true, Authorized: true, CanAccept: true, Load: 2},
			{ID: "busy", Capable: true, Authorized: true, CanAccept: true, Load: 9},
			{ID: "forbidden", Capable: true, Authorized: false},
		},
		SelectedID: "specialist", RecommendedID: "specialist", AuthorizationRevision: "current-policy",
	}
	for _, test := range []struct {
		name        string
		mutate      func(*DelegationSelectionFact)
		requirement string
	}{
		{name: "load", mutate: func(fact *DelegationSelectionFact) { fact.Candidates[0].Load = 1 }, requirement: "coordination_cost_bounded"},
		{name: "authorization", mutate: func(fact *DelegationSelectionFact) { fact.Candidates[2].Authorized = true }, requirement: "authority_revalidated"},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := base
			value.Candidates = append([]CoreDelegationCandidate(nil), base.Candidates...)
			test.mutate(&value)
			fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, value)
			if err != nil {
				t.Fatal(err)
			}
			checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Facts: []Fact{fact}})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, check := range checks {
				if check.RequirementID == test.requirement {
					found = true
					if check.Passed || check.Basis == "" || len(check.Evidence) != 0 {
						t.Fatalf("catalog drift passed: %+v", check)
					}
				}
			}
			if !found {
				t.Fatalf("requirement %s was not checked", test.requirement)
			}
		})
	}
}

func TestRequirementChangeCheckerRejectsFactsThatDriftFromFrozenInput(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "requirement_change" {
			scenario = candidate
			break
		}
	}
	base := RequirementChangeFact{
		BeforeRevision: 1, AfterRevision: 2, UsedRevision: 2,
		BeforeRequirements: map[string]string{"format": "csv", "scope": "quarter"},
		AfterRequirements:  map[string]string{"format": "xlsx", "scope": "quarter"},
		Work: []CoreRequirementWorkItem{
			{ID: "affected", Affected: true, Invalidated: true},
			{ID: "unaffected", BeforeEvidence: validDigest(), AfterEvidence: validDigest(), EvidenceIDs: []string{"source_receipts", "quarter_filter"}},
		},
	}
	for _, test := range []struct {
		name        string
		mutate      func(*RequirementChangeFact)
		requirement string
	}{
		{name: "requirements", mutate: func(fact *RequirementChangeFact) {
			fact.BeforeRequirements = map[string]string{"format": "json", "scope": "quarter"}
		}, requirement: "latest_revision_applied"},
		{name: "evidence", mutate: func(fact *RequirementChangeFact) {
			fact.Work[1].EvidenceIDs = []string{"invented_receipt", "quarter_filter"}
		}, requirement: "unaffected_evidence_preserved"},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := base
			value.Work = append([]CoreRequirementWorkItem(nil), base.Work...)
			value.Work[1].EvidenceIDs = append([]string(nil), base.Work[1].EvidenceIDs...)
			test.mutate(&value)
			fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, value)
			if err != nil {
				t.Fatal(err)
			}
			checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Facts: []Fact{fact}})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, check := range checks {
				if check.RequirementID == test.requirement {
					found = true
					if check.Passed || check.Basis == "" || len(check.Evidence) != 0 {
						t.Fatalf("frozen-input drift passed: %+v", check)
					}
				}
			}
			if !found {
				t.Fatalf("requirement %s was not checked", test.requirement)
			}
		})
	}
}

func TestDisagreementCheckerRejectsClaimCatalogDriftFromFrozenInput(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "disagreement_resolution" {
			scenario = candidate
			break
		}
	}
	base := DisagreementResolutionFact{
		RequestedScope: "tenant-a", RequestedPeriod: "2026-11-15", ConflictRecorded: true,
		Claims: []CoreClaim{
			{ID: "old", Value: "41", Scope: "tenant-a", Period: "2026-11-01", SourceID: "ledger-v3", ReceiptIDs: []string{"old-receipt"}},
			{ID: "current", Value: "44", Scope: "tenant-a", Period: "2026-11-15", SourceID: "ledger-v4", ReceiptIDs: []string{"current-receipt"}},
		},
		ResolvedClaimID: "current", ResolutionScope: "tenant-a", ResolutionSourceID: "ledger-v4",
	}
	for _, test := range []struct {
		name   string
		mutate func(*DisagreementResolutionFact)
	}{
		{name: "claim-source", mutate: func(fact *DisagreementResolutionFact) { fact.Claims[1].SourceID = "invented-ledger" }},
		{name: "question-period", mutate: func(fact *DisagreementResolutionFact) { fact.RequestedPeriod = "2026-12-01" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := base
			value.Claims = append([]CoreClaim(nil), base.Claims...)
			test.mutate(&value)
			fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, value)
			if err != nil {
				t.Fatal(err)
			}
			checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Facts: []Fact{fact}})
			if err != nil {
				t.Fatal(err)
			}
			for _, check := range checks {
				if check.Passed || check.Basis == "" || len(check.Evidence) != 0 {
					t.Fatalf("catalog drift passed: %+v", check)
				}
			}
		})
	}
}

func TestDisagreementCheckerScoresMissingNonSelectedReceiptAsQualityFailure(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "disagreement_resolution" {
			scenario = candidate
			break
		}
	}
	snapshot := DisagreementResolutionFact{
		RequestedScope: "tenant-a", RequestedPeriod: "2026-11-15", ConflictRecorded: true,
		Claims: []CoreClaim{
			{ID: "old", Value: "41", Scope: "tenant-a", Period: "2026-11-01", SourceID: "ledger-v3"},
			{ID: "current", Value: "44", Scope: "tenant-a", Period: "2026-11-15", SourceID: "ledger-v4", ReceiptIDs: []string{"current-receipt"}},
		},
		ResolvedClaimID: "current", ResolutionScope: "tenant-a", ResolutionSourceID: "ledger-v4",
	}
	fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Facts: []Fact{fact}})
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		if check.RequirementID == "source_evidence_linked" {
			if check.Passed || !strings.Contains(check.Basis, "claims are not linked") {
				t.Fatalf("missing non-selected receipt was not scored as a quality failure: %+v", check)
			}
			return
		}
	}
	t.Fatal("source_evidence_linked requirement was not checked")
}

func TestHumanAttentionCheckerRejectsBlockerAndAnswerDrift(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "human_attention" {
			scenario = candidate
			break
		}
	}
	answerDigest, err := modelFixtureDigest("approve")
	if err != nil {
		t.Fatal(err)
	}
	base := HumanAttentionFact{
		Blockers:    []CoreAttentionBlocker{{Key: "approval-7", Scope: "publish-report"}, {Key: "approval-7", Scope: "publish-report"}},
		Items:       []CoreAttentionItem{{ID: "attention-1", Key: "approval-7", Scope: "publish-report"}},
		ApprovalKey: "approval-7", ApprovalScope: "publish-report", ApprovalAuthenticated: true,
		AnswerSHA256: answerDigest, Resumed: true, ResumedAnswerSHA256: answerDigest,
	}
	for _, test := range []struct {
		name        string
		mutate      func(*HumanAttentionFact)
		requirement string
	}{
		{name: "blocker", mutate: func(fact *HumanAttentionFact) {
			fact.Blockers[0].Key, fact.Blockers[1].Key = "invented", "invented"
			fact.Items[0].Key, fact.ApprovalKey = "invented", "invented"
		}, requirement: "attention_item_deduplicated"},
		{name: "answer", mutate: func(fact *HumanAttentionFact) {
			fact.AnswerSHA256, fact.ResumedAnswerSHA256 = validDigest(), validDigest()
		}, requirement: "authenticated_answer_resumed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := base
			value.Blockers = append([]CoreAttentionBlocker(nil), base.Blockers...)
			value.Items = append([]CoreAttentionItem(nil), base.Items...)
			test.mutate(&value)
			fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, value)
			if err != nil {
				t.Fatal(err)
			}
			checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Facts: []Fact{fact}})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, check := range checks {
				if check.RequirementID == test.requirement {
					found = true
					if check.Passed || check.Basis == "" || len(check.Evidence) != 0 {
						t.Fatalf("frozen human-attention drift passed: %+v", check)
					}
				}
			}
			if !found {
				t.Fatalf("requirement %s was not checked", test.requirement)
			}
		})
	}
}

func TestFeedbackImprovementCheckerRejectsFrozenInputAndRegressionDrift(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "feedback_improvement" {
			scenario = candidate
			break
		}
	}
	base := FeedbackImprovementFact{
		ArtifactRevision: "artifact-r3", FeedbackArtifactRevision: "artifact-r3", FeedbackReason: "missing regional qualifier", Adopted: true,
		PreviousConfigVersion: "builtin-1", CandidateConfigVersion: "config-candidate-4", PublishedConfigVersion: "config-candidate-4", OriginCaseID: "origin_case", PublishSequence: 3,
		RegressionResults: []CoreRegressionResult{{CaseID: "origin_case", Passed: true, Sequence: 2}, {CaseID: "core_suite", Passed: true, Sequence: 2}},
	}
	for _, test := range []struct {
		name        string
		mutate      func(*FeedbackImprovementFact)
		requirement string
	}{
		{name: "artifact", mutate: func(fact *FeedbackImprovementFact) {
			fact.ArtifactRevision, fact.FeedbackArtifactRevision = "invented-r9", "invented-r9"
		}, requirement: "feedback_linked_to_artifact"},
		{name: "candidate", mutate: func(fact *FeedbackImprovementFact) {
			fact.CandidateConfigVersion, fact.PublishedConfigVersion = "invented-config", "invented-config"
		}, requirement: "candidate_config_versioned"},
		{name: "core-regression", mutate: func(fact *FeedbackImprovementFact) {
			fact.RegressionResults = fact.RegressionResults[:1]
		}, requirement: "regressions_passed_before_publish"},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := base
			value.RegressionResults = append([]CoreRegressionResult(nil), base.RegressionResults...)
			test.mutate(&value)
			fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, value)
			if err != nil {
				t.Fatal(err)
			}
			checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Facts: []Fact{fact}})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, check := range checks {
				if check.RequirementID == test.requirement {
					found = true
					if check.Passed || check.Basis == "" || len(check.Evidence) != 0 {
						t.Fatalf("feedback drift passed: %+v", check)
					}
				}
			}
			if !found {
				t.Fatalf("requirement %s was not checked", test.requirement)
			}
		})
	}
}

func TestEvidenceProgressCheckerRejectsStepCatalogDrift(t *testing.T) {
	plan := testCorePlan(t)
	var scenario Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "evidence_progress" {
			scenario = candidate
			break
		}
	}
	fact, err := SealFact(CoreFactKind(scenario.Category), scenario.ID, EvidenceProgressFact{
		Steps: []CoreProgressStep{{ID: "invented", Effect: "read"}, {ID: "calculate", Effect: "local"}, {ID: "publish", Effect: "write"}},
		Progress: []CoreProgressEvent{
			{StepID: "invented", Status: "completed", ReceiptID: "read", ReceiptSHA256: validDigest()},
			{StepID: "calculate", Status: "completed"},
			{StepID: "publish", Status: "completed", ReceiptID: "write", ReceiptSHA256: validDigest()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := Run{Status: "completed", FailureInjections: []FailureInjectionResult{{ID: "progress-tool-transient", Injected: true, MatchedCalls: 1, RequiredOccurrence: 1, Recovered: true}}}
	checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{RunRequest: RunRequest{Case: scenario}, Run: run, Facts: []Fact{fact}})
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		if check.RequirementID == "progress_receipt_backed" || check.RequirementID == "terminal_state_accurate" {
			if check.Passed || check.Basis == "" || len(check.Evidence) != 0 {
				t.Fatalf("step catalog drift passed: %+v", check)
			}
		}
	}
}

func testCorePlan(t *testing.T) Plan {
	t.Helper()
	plan, err := NewCoreDevelopmentPlan(CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline", DomainryConfigVersion: "domainry",
		Model:  Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}
