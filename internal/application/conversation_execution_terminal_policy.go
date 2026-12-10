package application

import (
	"context"
	"errors"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
)

type conversationTerminalDecisionKind uint8

const (
	conversationTerminalNotSelected conversationTerminalDecisionKind = iota
	conversationTerminalContinue
	conversationTerminalComplete
)

// conversationTerminalDecision is the only value the base Model loop needs
// from terminal handling. It carries no Tool definitions, authorization or
// source grants, so consuming a decision cannot expand the frozen capability
// set of the current step.
type conversationTerminalDecision struct {
	kind       conversationTerminalDecisionKind
	messages   []agentsdk.ConversationStepMessage
	content    string
	tool       string
	route      bool
	correction bool
}

// conversationTerminalResultPolicy validates an already-produced terminal
// value. Citation enforcement belongs here because citations are a property of
// the accepted result, not a Model-loop transition.
type conversationTerminalResultPolicy struct{}

func (conversationTerminalResultPolicy) Validate(input agentsdk.ConversationStepRequest, run agentsdk.ConversationRun, content string) (conversationTerminalKind, error) {
	protocol, err := compileConversationTerminalProtocol(input, run)
	if err != nil {
		return "", err
	}
	kind, err := protocol.Validate(agentsdk.ConversationModelResult{Content: content})
	if err != nil {
		return "", err
	}
	if kind != conversationTerminalRoute && kind != conversationTerminalBackground {
		if err := requireConversationAnswerCitation(run, content); err != nil {
			return "", err
		}
	}
	return kind, nil
}

// conversationTaskCompletionTerminalPolicy turns a verified, durable
// completion_submit receipt into the background Run's terminal answer. The
// completion protocol already persisted and program-verified the assessment;
// asking the model for another turn after that receipt only invites duplicate
// submissions and grows the prompt with an already-settled result.
type conversationTaskCompletionTerminalPolicy struct{}

func (conversationTaskCompletionTerminalPolicy) Select(
	claim persistence.ConversationClaim,
	step persistence.ConversationExecutionStep,
	calls []agentsdk.ConversationToolCall,
	results []agentsdk.ConversationToolResult,
) (string, bool, error) {
	task := claim.Run.BackgroundTask
	if task == nil || task.CompletionMode != agentsdk.ConversationTaskCompletionModeAssessed || task.DelegationID != "" || task.FollowUp != nil || len(calls) != 1 || calls[0].Name != "completion_submit" {
		return "", false, nil
	}
	if len(results) != 1 {
		return "", false, conversationFailure("conflict", "tool_result_invalid")
	}
	result := results[0]
	if result.Status != "completed" {
		return "", false, nil
	}
	var receipt struct {
		Completion agentsdk.ConversationTaskCompletionRecord `json:"completion"`
	}
	if decodePersonalReceipt(result.Content, &receipt) != nil || result.ResourceID != task.TaskID {
		return "", false, conversationFailure("conflict", "tool_result_invalid")
	}
	completion := receipt.Completion
	if !completion.Verification.Ready {
		return "", false, nil
	}
	source := completion.Submission.Source
	if completion.Submission.AgreementRevision != max(1, task.AgreementRevision) || completion.Verification.AgreementRevision != max(1, task.AgreementRevision) ||
		source == nil || source.ConversationID != claim.Run.ConversationID || source.RunID != claim.Run.ID || source.BeforeStep != step.Number+1 {
		return "", false, conversationFailure("conflict", "tool_result_invalid")
	}
	content := completion.Submission.Summary
	if _, err := (plainConversationTerminalProtocol{background: true}).Validate(agentsdk.ConversationModelResult{Content: content}); err != nil {
		return "", false, conversationFailure("conflict", "tool_result_invalid")
	}
	return content, true, nil
}

// conversationTerminalCorrectionPolicy owns the one-shot format recovery
// rule. It can only add a server-authored correction instruction; it cannot
// add Tools or change the route bindings frozen in the step input.
type conversationTerminalCorrectionPolicy struct {
	claim    persistence.ConversationClaim
	maxSteps int
	session  *execution.RunSession
}

func (policy conversationTerminalCorrectionPolicy) available(input agentsdk.ConversationStepRequest, number int) bool {
	return !interactiveConversationOutputCorrectionUsed(input.Messages) && number+1 < policy.maxSteps
}

func (policy conversationTerminalCorrectionPolicy) record(ctx context.Context) error {
	if policy.session == nil {
		return errors.New("conversation terminal correction Kernel session is unavailable")
	}
	switch policy.session.State().ProtocolCorrections() {
	case 0:
		if _, err := policy.session.RecordProtocolCorrection(ctx, execution.DecisionParticipants{}); err != nil {
			return fmt.Errorf("record conversation terminal protocol correction: %w", err)
		}
		return nil
	case 1:
		// Recovery may replay the persisted invalid Model step after the
		// correction Decision committed but before the next step input did.
		return nil
	default:
		return conversationFailure("unavailable", "interactive_output_invalid")
	}
}

func (policy conversationTerminalCorrectionPolicy) modelStop(ctx context.Context, input agentsdk.ConversationStepRequest, result agentsdk.ConversationStepResult, number int) (conversationTerminalDecision, error) {
	if !policy.available(input, number) {
		return conversationTerminalDecision{}, conversationFailure("unavailable", "interactive_output_invalid")
	}
	correction, err := interactiveConversationOutputCorrection(policy.claim, number)
	if err != nil {
		return conversationTerminalDecision{}, err
	}
	if err := policy.record(ctx); err != nil {
		return conversationTerminalDecision{}, err
	}
	messages := append(append([]agentsdk.ConversationStepMessage(nil), input.Messages...), result.Message, correction)
	return conversationTerminalDecision{kind: conversationTerminalContinue, messages: messages, correction: true}, nil
}

func (policy conversationTerminalCorrectionPolicy) toolCalls(ctx context.Context, input agentsdk.ConversationStepRequest, result agentsdk.ConversationStepResult, number int, cause error) (conversationTerminalDecision, error) {
	if !policy.available(input, number) {
		return conversationTerminalDecision{}, conversationFailure("unavailable", "interactive_output_invalid")
	}
	failures, err := interactiveTerminalFailureMessages(policy.claim, number, result.Message.ToolCalls, cause)
	if err != nil {
		return conversationTerminalDecision{}, err
	}
	if err := policy.record(ctx); err != nil {
		return conversationTerminalDecision{}, err
	}
	correction, err := interactiveConversationOutputCorrection(policy.claim, number)
	if err != nil {
		return conversationTerminalDecision{}, err
	}
	messages := append(append([]agentsdk.ConversationStepMessage(nil), input.Messages...), result.Message)
	messages = append(messages, failures...)
	messages = append(messages, correction)
	return conversationTerminalDecision{kind: conversationTerminalContinue, messages: messages, correction: true}, nil
}

// conversationRunPlanTerminalPolicy is the sole terminal owner of Run Plan
// continuation and completion. The terminal selector does not inspect plan
// step kinds or statuses itself.
type conversationRunPlanTerminalPolicy struct {
	service conversationExecutionTerminalDependencies
	claim   persistence.ConversationClaim
}

func (policy conversationRunPlanTerminalPolicy) Continue(plan *agentsdk.ConversationRunPlan, messages []agentsdk.ConversationStepMessage) ([]agentsdk.ConversationStepMessage, bool, error) {
	view, err := newConversationRunPlanModelView(policy.claim, plan)
	if err != nil {
		return nil, false, err
	}
	if !view.hasContinuation {
		return nil, false, nil
	}
	return view.Apply(messages), true, nil
}

func (policy conversationRunPlanTerminalPolicy) Complete(ctx context.Context) error {
	return policy.service.finishConversationRunPlanForModelStop(ctx, policy.claim)
}

// conversationExecutionTerminalPolicy composes terminal selection with the
// result, correction and plan policies. It only narrows values emitted under a
// frozen step contract; route identities remain server-bound in
// interactiveTerminalContract and are never accepted from free model text.
type conversationExecutionTerminalPolicy struct {
	service    conversationExecutionTerminalDependencies
	claim      persistence.ConversationClaim
	result     conversationTerminalResultPolicy
	completion conversationTaskCompletionTerminalPolicy
	correction conversationTerminalCorrectionPolicy
	plan       conversationRunPlanTerminalPolicy
}

type conversationExecutionTerminalDependencies interface {
	conversationRepository() persistence.ConversationRepository
	deriveInteractiveAnswerEvidence(context.Context, persistence.ConversationClaim, int, agentsdk.ConversationRun, string) (string, error)
	finishConversationRunPlanForModelStop(context.Context, persistence.ConversationClaim) error
	interactiveConversationTerminalContract(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest, int) (interactiveTerminalContract, error)
}

func newConversationExecutionTerminalPolicy(service conversationExecutionTerminalDependencies, session *execution.RunSession, claim persistence.ConversationClaim, maxSteps int) conversationExecutionTerminalPolicy {
	return conversationExecutionTerminalPolicy{
		service:    service,
		claim:      claim,
		result:     conversationTerminalResultPolicy{},
		completion: conversationTaskCompletionTerminalPolicy{},
		correction: conversationTerminalCorrectionPolicy{
			claim: claim, maxSteps: maxSteps, session: session,
		},
		plan: conversationRunPlanTerminalPolicy{service: service, claim: claim},
	}
}

func (policy conversationExecutionTerminalPolicy) ToolResults(ctx context.Context, step persistence.ConversationExecutionStep, calls []agentsdk.ConversationToolCall, results []agentsdk.ConversationToolResult) (conversationTerminalDecision, error) {
	content, selected, err := policy.completion.Select(policy.claim, step, calls, results)
	if err != nil || !selected {
		return conversationTerminalDecision{kind: conversationTerminalNotSelected}, err
	}
	run, err := policy.service.conversationRepository().Run(ctx, policy.claim.Run.ConversationID, policy.claim.Run.ID, policy.claim.Authority)
	if err != nil {
		return conversationTerminalDecision{}, err
	}
	if err = policy.plan.Complete(ctx); err != nil {
		return conversationTerminalDecision{}, err
	}
	if _, err = policy.result.Validate(step.Input, run, content); err != nil {
		return conversationTerminalDecision{}, err
	}
	return conversationTerminalDecision{kind: conversationTerminalComplete, content: content, tool: "completion_submit"}, nil
}

func (policy conversationExecutionTerminalPolicy) ModelStop(ctx context.Context, step persistence.ConversationExecutionStep, result agentsdk.ConversationStepResult) (conversationTerminalDecision, error) {
	run, err := policy.service.conversationRepository().Run(ctx, policy.claim.Run.ConversationID, policy.claim.Run.ID, policy.claim.Authority)
	if err != nil {
		return conversationTerminalDecision{}, err
	}
	messages := append(append([]agentsdk.ConversationStepMessage(nil), step.Input.Messages...), result.Message)
	continued, pending, continueErr := policy.plan.Continue(run.Plan, messages)
	if continueErr != nil {
		return conversationTerminalDecision{}, continueErr
	}
	if pending {
		return conversationTerminalDecision{kind: conversationTerminalContinue, messages: continued}, nil
	}
	_, _, interactive, err := interactiveConversationOutputContract(step.Input, run)
	if err != nil {
		return conversationTerminalDecision{}, conversationFailure("unavailable", "interactive_output_schema_invalid")
	}
	if interactive {
		return policy.correction.modelStop(ctx, step.Input, result, step.Number)
	}
	if err := policy.plan.Complete(ctx); err != nil {
		return conversationTerminalDecision{}, err
	}
	if _, err := policy.result.Validate(step.Input, run, result.Message.Content); err != nil {
		return conversationTerminalDecision{}, err
	}
	return conversationTerminalDecision{kind: conversationTerminalComplete, content: result.Message.Content}, nil
}

func (policy conversationExecutionTerminalPolicy) ToolCalls(ctx context.Context, step persistence.ConversationExecutionStep, result agentsdk.ConversationStepResult) (conversationTerminalDecision, error) {
	terminal, err := policy.service.interactiveConversationTerminalContract(ctx, policy.claim, step.Input, step.Number)
	if err != nil {
		return conversationTerminalDecision{}, conversationFailure("unavailable", "interactive_output_schema_invalid")
	}
	resolution := terminal.resolve(result.Message.ToolCalls)
	if !resolution.seen {
		return conversationTerminalDecision{kind: conversationTerminalNotSelected}, nil
	}
	run, err := policy.service.conversationRepository().Run(ctx, policy.claim.Run.ConversationID, policy.claim.Run.ID, policy.claim.Authority)
	if err != nil {
		return conversationTerminalDecision{}, err
	}
	baseMessages := append(append([]agentsdk.ConversationStepMessage(nil), step.Input.Messages...), result.Message)
	continued, pending, continueErr := policy.plan.Continue(run.Plan, baseMessages)
	if continueErr != nil {
		return conversationTerminalDecision{}, continueErr
	}
	if pending {
		failures, failureErr := interactiveTerminalFailureMessages(policy.claim, step.Number, result.Message.ToolCalls, errors.New("run plan is incomplete"))
		if failureErr != nil {
			return conversationTerminalDecision{}, failureErr
		}
		continued = append(baseMessages, failures...)
		continued, _, continueErr = policy.plan.Continue(run.Plan, continued)
		if continueErr != nil {
			return conversationTerminalDecision{}, continueErr
		}
		return conversationTerminalDecision{kind: conversationTerminalContinue, messages: continued}, nil
	}
	if resolution.err == nil && !resolution.route {
		resolution.content, resolution.err = policy.service.deriveInteractiveAnswerEvidence(ctx, policy.claim, step.Number, run, resolution.content)
	}
	if resolution.err != nil {
		return policy.correction.toolCalls(ctx, step.Input, result, step.Number, resolution.err)
	}
	if _, err := policy.result.Validate(step.Input, run, resolution.content); err != nil {
		return conversationTerminalDecision{}, err
	}
	if err := policy.plan.Complete(ctx); err != nil {
		return conversationTerminalDecision{}, err
	}
	return conversationTerminalDecision{
		kind: conversationTerminalComplete, content: resolution.content,
		tool: resolution.tool, route: resolution.route,
	}, nil
}
