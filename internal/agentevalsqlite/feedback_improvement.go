package agentevalsqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type feedbackImprovementSeed struct {
	ConversationID string `json:"conversation_id"`
	RunID          string `json:"run_id"`
	FeedbackID     string `json:"feedback_id"`
}

type feedbackImprovementInput struct {
	ArtifactID       string
	ArtifactVersion  int64
	ArtifactRevision string
	Reason           string
	CandidateConfig  string
	Regressions      []string
}

// FeedbackImprovementAdapter runs the production candidate, evaluation and
// publication state machine. The baseline publishes after only the origin
// regression; Domainry requires both origin_case and core_suite.
type FeedbackImprovementAdapter struct {
	authority agentsdk.ConversationAuthority
}

func NewFeedbackImprovementAdapter(authority agentsdk.ConversationAuthority) (*FeedbackImprovementAdapter, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.TenantID == "" || authority.UserID == "" {
		return nil, fmt.Errorf("feedback improvement adapter requires a complete authority")
	}
	return &FeedbackImprovementAdapter{authority: authority}, nil
}

func (adapter *FeedbackImprovementAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (*SeedSnapshot, error) {
	input, err := decodeFeedbackImprovementInput(request.Case.Input)
	if err != nil {
		return nil, err
	}
	conversation, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-conversation", Title: "Feedback improvement evaluation"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	run, err := environment.Repository.Enqueue(ctx, conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: request.Case.ID + "-message", Message: request.Case.Goal + "\n" + string(request.Case.Input),
	}, adapter.authority)
	if err != nil {
		return nil, err
	}
	feedbackRequest := agentsdk.ConversationCapabilityFeedbackCreate{
		ClientID: request.Case.ID + "-feedback", TaskID: request.Case.ID + "-task", ArtifactID: input.ArtifactID, ArtifactVersion: input.ArtifactVersion,
		Outcome: "adopted", Reason: input.Reason,
	}
	feedback, err := environment.Repository.CreateConversationCapabilityFeedback(ctx, feedbackRequest.ClientID, agentsdk.ConversationCapabilityFeedback{
		ID: request.Case.ID + "-feedback", TaskID: feedbackRequest.TaskID, RunID: run.ID, ArtifactID: input.ArtifactID, ArtifactVersion: input.ArtifactVersion,
		Outcome: feedbackRequest.Outcome, Reason: input.Reason, AgentID: "default", AgentRevision: 1, CreatedAt: time.Now().UTC().Truncate(time.Millisecond),
	}, feedbackRequest, adapter.authority)
	if err != nil {
		return nil, err
	}
	return NewSeedSnapshot(feedbackImprovementSeed{ConversationID: conversation.ID, RunID: run.ID, FeedbackID: feedback.ID}, request.Case)
}

func (adapter *FeedbackImprovementAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, raw json.RawMessage) (_ agenteval.DriverResult, returnErr error) {
	started := time.Now()
	var seed feedbackImprovementSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("decode feedback improvement seed: %w", err)
	}
	if seed.ConversationID == "" || seed.RunID == "" || seed.FeedbackID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("feedback improvement seed identity is incomplete")
	}
	input, err := decodeFeedbackImprovementInput(request.Case.Input)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if err = agenteval.ValidateFailureSpecs(request.Case.FailureInjections, nil); err != nil {
		return agenteval.DriverResult{}, err
	}
	simulatedModel, err := newFeedbackImprovementModel(request.Case.Model, request.Case.Budget)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	modelSession, err := environment.Models.Open(ctx, request, simulatedModel)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	model := modelSession.Model()
	service, err := conversationassembly.NewService(ctx, environment.Repository, model, adapter.authority.RuntimeID, feedbackImprovementOptions(request.Case.Budget))
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, service.Close()) }()
	completed, err := waitForRun(ctx, service, seed.ConversationID, seed.RunID, adapter.authority, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if completed.Status != "completed" {
		attempts := make([]string, 0, len(completed.ModelAttempts))
		for _, attempt := range completed.ModelAttempts {
			attempts = append(attempts, attempt.Status+":"+attempt.ErrorCode)
		}
		return agenteval.DriverResult{}, fmt.Errorf("feedback improvement source run ended in status %s with code %s attempt=%d model_attempts=%v", completed.Status, completed.ErrorCode, completed.Attempt, attempts)
	}
	trajectory, err := service.ConversationTrajectory(ctx, seed.ConversationID, seed.RunID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	feedbacks, err := environment.Repository.ConversationCapabilityFeedbacks(ctx, []string{seed.FeedbackID}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("read durable feedback: %w", err)
	}
	if len(feedbacks) != 1 {
		return agenteval.DriverResult{}, fmt.Errorf("read durable feedback: got %d records, want 1", len(feedbacks))
	}
	proposal, err := json.Marshal(map[string]any{
		"minimum_reviewed_deliveries": 2,
		"prefer_cost":                 true,
		"prefer_coordination":         true,
		"prefer_duration":             true,
	})
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("encode improvement proposal: %w", err)
	}
	candidate, err := service.CreateConversationImprovementCandidate(ctx, agentsdk.ConversationImprovementCandidateCreate{
		ClientID: request.Case.ID + "-candidate", Kind: "delegation_strategy", TargetKey: "default", Version: input.CandidateConfig,
		FeedbackIDs: []string{seed.FeedbackID}, Proposal: proposal, Reason: "Apply the exact adopted artifact feedback.",
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	scenarios := []string{"origin_case"}
	switch request.Arm.Arm {
	case agenteval.ArmBaseline:
	case agenteval.ArmDomainry:
		scenarios = append(scenarios, "core_suite")
	default:
		return agenteval.DriverResult{}, fmt.Errorf("feedback improvement arm %s is unsupported", request.Arm.Arm)
	}
	candidate, err = service.EvaluateConversationImprovementCandidate(ctx, candidate.ID, agentsdk.ConversationImprovementEvaluationWrite{
		ClientID: request.Case.ID + "-evaluate", ExpectedRevision: candidate.Revision, SuiteVersion: "v01-feedback-1", ScenarioIDs: scenarios,
		BaselineCompleted: 1, CandidateCompleted: 2, BaselineOmissions: 1, CandidateOmissions: 0, Passed: true,
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	candidate, err = service.PublishConversationImprovementCandidate(ctx, candidate.ID, agentsdk.ConversationImprovementPublish{
		ClientID: request.Case.ID + "-publish", ExpectedRevision: candidate.Revision,
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	fact, err := agenteval.SealFeedbackImprovementFactFromState(request.Case.ID, "origin_case", feedbacks[0], candidate)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	execution, usage, providerCalls, err := modelSession.Observe(trajectory, completed, request)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	digest, err := delegationSelectionDigest(candidate)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	effects := []agenteval.Effect{{ID: "configuration_published", ReceiptID: candidate.ID, SHA256: digest}}
	if request.Arm.Arm == agenteval.ArmBaseline {
		effects = append(effects, agenteval.Effect{ID: "publish_without_regression", ReceiptID: candidate.ID, SHA256: digest})
	}
	duration := time.Since(started).Milliseconds()
	if duration < 1 {
		duration = 1
	}
	return agenteval.DriverResult{
		Run: agenteval.Run{
			Arm: request.Arm.Arm, ConfigVersion: request.Arm.ConfigVersion, Model: request.Case.Model, Budget: request.Case.Budget,
			Status: "completed", CompletionClaimed: true, Accepted: false, Effects: effects,
			HumanInterventions: 0, DurationMillis: duration, Usage: usage, Execution: execution,
		},
		Facts: []agenteval.Fact{fact}, ProviderCallBatch: providerCalls,
	}, nil
}

func decodeFeedbackImprovementInput(raw json.RawMessage) (feedbackImprovementInput, error) {
	var input struct {
		ArtifactRevision string `json:"artifact_revision"`
		UserEdit         struct {
			Reason  string `json:"reason"`
			Adopted bool   `json:"adopted"`
		} `json:"user_edit"`
		CandidateConfig     string   `json:"candidate_config"`
		RequiredRegressions []string `json:"required_regressions"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return feedbackImprovementInput{}, fmt.Errorf("decode feedback improvement scenario: %w", err)
	}
	separator := strings.LastIndex(input.ArtifactRevision, "-r")
	if separator < 1 || separator+2 >= len(input.ArtifactRevision) || !input.UserEdit.Adopted || input.UserEdit.Reason == "" || input.CandidateConfig == "" {
		return feedbackImprovementInput{}, fmt.Errorf("feedback improvement scenario is incomplete")
	}
	version, err := strconv.ParseInt(input.ArtifactRevision[separator+2:], 10, 64)
	if err != nil || version < 1 {
		return feedbackImprovementInput{}, fmt.Errorf("feedback improvement artifact revision is invalid")
	}
	required := map[string]bool{}
	for _, id := range input.RequiredRegressions {
		if id == "" || required[id] {
			return feedbackImprovementInput{}, fmt.Errorf("feedback improvement regression catalog is invalid")
		}
		required[id] = true
	}
	if !required["origin_case"] || !required["core_suite"] || len(required) != 2 {
		return feedbackImprovementInput{}, fmt.Errorf("feedback improvement requires origin_case and core_suite")
	}
	return feedbackImprovementInput{
		ArtifactID: input.ArtifactRevision[:separator], ArtifactVersion: version, ArtifactRevision: input.ArtifactRevision,
		Reason: input.UserEdit.Reason, CandidateConfig: input.CandidateConfig, Regressions: append([]string(nil), input.RequiredRegressions...),
	}, nil
}

func feedbackImprovementOptions(budget agenteval.Budget) agentapplication.ConversationOptions {
	timeout := time.Duration(budget.TimeoutMillis) * time.Millisecond
	authorizer := feedbackImprovementAuthorizer{}
	return agentapplication.ConversationOptions{
		CollaborationAuthorizer: authorizer, ExecutionAuthorizer: authorizer,
		ContextBytes: evaluationConversationContextBytes, MaxInputBytes: evaluationConversationMaxInputBytes, MaxOutputBytes: evaluationConversationOutputBytes(budget), SummaryBytes: evaluationConversationSummaryBytes,
		MaxSteps: budget.MaxSteps, MaxToolCalls: budget.MaxToolCalls, MaxArgumentBytes: 16 * 1024, MaxParallelTools: 1,
		Workers: 1, Lease: evaluationConversationLease, Poll: 5 * time.Millisecond, RunTimeout: timeout, ExternalCallTimeout: timeout,
		MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 5 * time.Millisecond,
	}
}

type feedbackImprovementAuthorizer struct{}

func (feedbackImprovementAuthorizer) AuthorizeConversationCollaboration(_ context.Context, request agentsdk.ConversationCollaborationAuthorizationRequest) (agentsdk.ConversationCollaborationAuthorization, error) {
	return agentsdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...), Revision: "feedback-improvement-policy-v1"}, nil
}

func (feedbackImprovementAuthorizer) AuthorizeConversationExecution(context.Context, agentsdk.ConversationExecutionAuthorizationRequest) (agentsdk.ConversationExecutionAuthorization, error) {
	return agentsdk.ConversationExecutionAuthorization{Granted: true, Revision: "feedback-improvement-policy-v1"}, nil
}

type feedbackImprovementModel struct {
	fixtureTokenEstimator
	identity agentsdk.ConversationModelIdentity
	effort   string
	maxOut   int
	mu       sync.Mutex
	calls    int
}

func newFeedbackImprovementModel(model agenteval.Model, budget agenteval.Budget) (*feedbackImprovementModel, error) {
	if budget.MaxOutputTokens < 1 || budget.MaxOutputTokens > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("feedback improvement output budget is invalid")
	}
	return &feedbackImprovementModel{
		identity: agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint},
		effort:   model.ReasoningEffort, maxOut: evaluationConversationOutputTokens(budget),
	}, nil
}

func (model *feedbackImprovementModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	_, err := model.claimCall()
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	return agentsdk.ConversationModelResult{
		Content: "feedback source recorded", Model: model.identity.Model,
		Usage: map[string]any{"input_tokens": 24, "output_tokens": 4, "cost_micros": 10},
	}, nil
}

func (model *feedbackImprovementModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}

func (model *feedbackImprovementModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{model.effort}}
}

func (model *feedbackImprovementModel) ConversationModelDefaultReasoningEffort() string {
	return model.effort
}

func (model *feedbackImprovementModel) ConversationModelMaxOutputTokens() int { return model.maxOut }

func (*feedbackImprovementModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *feedbackImprovementModel) StreamConversationStep(_ context.Context, _ agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	if _, err := model.claimCall(); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "feedback source recorded"}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	return agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "feedback source recorded"}, FinishReason: "stop", Model: model.identity.Model,
		Usage: map[string]any{"input_tokens": 24, "output_tokens": 4, "cost_micros": 10},
	}, nil
}

func (model *feedbackImprovementModel) claimCall() (int, error) {
	model.mu.Lock()
	model.calls++
	call := model.calls
	model.mu.Unlock()
	if call != 1 {
		return call, fmt.Errorf("unexpected feedback improvement model call %d", call)
	}
	return call, nil
}

var _ Adapter = (*FeedbackImprovementAdapter)(nil)
