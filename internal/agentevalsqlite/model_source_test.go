package agentevalsqlite

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
)

type attestedEvaluationFixtureModel struct {
	*feedbackImprovementModel
}

func (model *attestedEvaluationFixtureModel) StreamConversation(ctx context.Context, request agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
	result, err := model.GenerateConversation(ctx, request)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	if err = emit(result.Content); err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	return result, nil
}

func (*attestedEvaluationFixtureModel) ConversationModelFactoryVersion() string {
	return "evaluation-model-source-test.v1"
}

func (*attestedEvaluationFixtureModel) ConversationModelExternalEndpointSHA256() string {
	return strings.Repeat("a", 64)
}

func (*attestedEvaluationFixtureModel) ConversationModelChatMaxOutputTokensField() string { return "" }

func TestExternalEvaluationModelSourceCreatesIsolatedRecordedSessions(t *testing.T) {
	request := evaluationModelRequest()
	factoryCalls := 0
	source, err := NewExternalEvaluationModelSource(ExternalModelFactoryFunc(func(context.Context, agenteval.RunRequest) (agentsdk.ConversationModel, error) {
		factoryCalls++
		model, modelErr := newFeedbackImprovementModel(request.Case.Model, request.Case.Budget)
		if modelErr != nil {
			return nil, modelErr
		}
		return &attestedEvaluationFixtureModel{feedbackImprovementModel: model}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		session, openErr := source.Open(t.Context(), request, nil)
		if openErr != nil {
			t.Fatal(openErr)
		}
		if !session.External() || session.Model() == nil {
			t.Fatal("external model session was not recorded")
		}
		if _, callErr := session.Model().GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{Purpose: "evaluation", IdempotencyKey: "call"}); callErr != nil {
			t.Fatal(callErr)
		}
		batch, batchErr := session.recorder.Batch(agenteval.ExternalProviderCallScope{
			SuiteID: request.SuiteID, Split: request.Split, CaseID: request.Case.ID, Arm: request.Arm.Arm,
			Workload: agenteval.ProviderWorkloadExecution,
		})
		if batchErr != nil || len(batch.Calls) != 1 {
			t.Fatalf("batch=%+v err=%v", batch, batchErr)
		}
	}
	if factoryCalls != 2 {
		t.Fatalf("factory calls=%d want=2", factoryCalls)
	}
}

func TestExternalEvaluationModelSourceRejectsFrozenIdentityDrift(t *testing.T) {
	request := evaluationModelRequest()
	source, err := NewExternalEvaluationModelSource(ExternalModelFactoryFunc(func(context.Context, agenteval.RunRequest) (agentsdk.ConversationModel, error) {
		drifted := request.Case.Model
		drifted.Model = "different-model"
		model, modelErr := newFeedbackImprovementModel(drifted, request.Case.Budget)
		if modelErr != nil {
			return nil, modelErr
		}
		return &attestedEvaluationFixtureModel{feedbackImprovementModel: model}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = source.Open(t.Context(), request, nil); err == nil || !strings.Contains(err.Error(), "drifted from the frozen model identity") {
		t.Fatalf("identity drift was accepted: %v", err)
	}
}

func TestEvaluationModelSessionAttachesInterruptedProviderCallsWithoutLeakingPayload(t *testing.T) {
	request := evaluationModelRequest()
	request.Repeat = 2
	source, err := NewExternalEvaluationModelSource(ExternalModelFactoryFunc(func(context.Context, agenteval.RunRequest) (agentsdk.ConversationModel, error) {
		model, modelErr := newFeedbackImprovementModel(request.Case.Model, request.Case.Budget)
		if modelErr != nil {
			return nil, modelErr
		}
		return &attestedEvaluationFixtureModel{feedbackImprovementModel: model}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	empty, err := source.Open(t.Context(), request, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyCause := errors.New("failure before Provider I/O")
	if attached := empty.AttachFailureEvidence(request, emptyCause); attached != emptyCause {
		t.Fatalf("zero-call failure was unnecessarily wrapped: %v", attached)
	}

	session, err := source.Open(t.Context(), request, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Model().GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{
		Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "private interrupted prompt"}}, Purpose: "evaluation", IdempotencyKey: "private-interrupted-key",
	}); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("workflow timed out")
	attached := session.AttachFailureEvidence(request, cause)
	if !errors.Is(attached, cause) {
		t.Fatalf("original failure cause was lost: %v", attached)
	}
	var failure *agenteval.InterruptedRunProviderCallError
	if !errors.As(attached, &failure) {
		t.Fatalf("Provider evidence was not attached: %v", attached)
	}
	batch := failure.ProviderCallBatch()
	if batch.Scope.Repeat != 2 || batch.Scope.CaseID != request.Case.ID || batch.Scope.Arm != request.Arm.Arm || len(batch.Calls) != 1 {
		t.Fatalf("interrupted Provider batch=%+v", batch)
	}
	raw, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private interrupted prompt") || strings.Contains(string(raw), "private-interrupted-key") {
		t.Fatalf("interrupted Provider evidence leaked payload: %s", raw)
	}
}

func evaluationModelRequest() agenteval.RunRequest {
	model := agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"}
	budget := agenteval.Budget{MaxSteps: 8, MaxToolCalls: 8, MaxInputTokens: 32_000, MaxOutputTokens: 4_000, TimeoutMillis: 30_000}
	return agenteval.RunRequest{
		SuiteID: "suite", Split: "development", Arm: agenteval.ArmPlan{Arm: agenteval.ArmDomainry, ConfigVersion: "domainry-v1"},
		Case: agenteval.Scenario{ID: "case", Category: "feedback_improvement", Model: model, Budget: budget},
	}
}
