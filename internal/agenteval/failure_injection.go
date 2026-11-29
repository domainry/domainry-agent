package agenteval

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const (
	FailureStageModelGenerate = "model_generate"
	FailureStageModelStep     = "model_step"
	FailureStageToolCatalog   = "tool_catalog"
	FailureStageToolAuthorize = "tool_authorize"
	FailureStageToolInvoke    = "tool_invoke"
	FailureStageToolReconcile = "tool_reconcile"
)

var failureStages = map[string]bool{
	FailureStageModelGenerate: true,
	FailureStageModelStep:     true,
	FailureStageToolCatalog:   true,
	FailureStageToolAuthorize: true,
	FailureStageToolInvoke:    true,
	FailureStageToolReconcile: true,
}

// FailureSpec identifies a real boundary call that must fail. Occurrence is
// counted only among calls matching Stage and Target, making a targeted tool
// failure deterministic even when independent reads execute concurrently.
// Model-generate targets match Purpose, model-step targets match the exact
// idempotency key, and tool targets match the model-issued call ID.
type FailureSpec struct {
	ID                     string `json:"id"`
	Stage                  string `json:"stage"`
	Target                 string `json:"target,omitempty"`
	Occurrence             int    `json:"occurrence"`
	ErrorClass             string `json:"error_class,omitempty"`
	ErrorCode              string `json:"error_code"`
	Retryable              bool   `json:"retryable"`
	RetryAfterMilliseconds int64  `json:"retry_after_ms,omitempty"`
}

type failureState struct {
	spec    FailureSpec
	matched int
	fired   bool
}

// FailureInjector is shared by its model and tool adapters. The injector is
// scenario-local: reusing it across runs would make occurrence counts depend
// on execution order and is rejected by the driver's ownership model.
type FailureInjector struct {
	mu     sync.Mutex
	states []failureState
}

func NewFailureInjector(specs []FailureSpec) (*FailureInjector, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("failure injector requires at least one specification")
	}
	states := make([]failureState, 0, len(specs))
	ids, boundaries := map[string]bool{}, map[string]bool{}
	for index, spec := range specs {
		spec.ID = strings.TrimSpace(spec.ID)
		spec.Stage = strings.TrimSpace(spec.Stage)
		spec.Target = strings.TrimSpace(spec.Target)
		spec.ErrorClass = strings.TrimSpace(spec.ErrorClass)
		spec.ErrorCode = strings.TrimSpace(spec.ErrorCode)
		if spec.ID == "" || ids[spec.ID] || !failureStages[spec.Stage] || spec.Occurrence < 1 || spec.ErrorCode == "" || spec.RetryAfterMilliseconds < 0 {
			return nil, fmt.Errorf("failure specification %d is invalid", index)
		}
		boundary := fmt.Sprintf("%s\x00%s\x00%d", spec.Stage, spec.Target, spec.Occurrence)
		if boundaries[boundary] {
			return nil, fmt.Errorf("failure specification %d duplicates a boundary", index)
		}
		ids[spec.ID], boundaries[boundary] = true, true
		states = append(states, failureState{spec: spec})
	}
	return &FailureInjector{states: states}, nil
}

// ValidateFailureSpecs binds code-owned fault mechanics to the failures
// declared in the detached scenario. Missing, additional or stage-shifted
// faults invalidate the run before any recovery metric can be reported.
func ValidateFailureSpecs(planned []FailureInjection, specs []FailureSpec) error {
	if len(planned) != len(specs) {
		return fmt.Errorf("planned %d failures but configured %d specifications", len(planned), len(specs))
	}
	configured := make(map[string]string, len(specs))
	for _, spec := range specs {
		if _, duplicated := configured[spec.ID]; duplicated {
			return fmt.Errorf("failure specification %s is duplicated", spec.ID)
		}
		configured[spec.ID] = spec.Stage
	}
	for _, failure := range planned {
		stage, found := configured[failure.ID]
		if !found || stage != failure.Stage {
			return fmt.Errorf("planned failure %s at %s has no exact specification", failure.ID, failure.Stage)
		}
	}
	return nil
}

func (injector *FailureInjector) before(stage, target string) *FailureSpec {
	injector.mu.Lock()
	defer injector.mu.Unlock()
	var fired *FailureSpec
	for index := range injector.states {
		state := &injector.states[index]
		if state.fired || state.spec.Stage != stage || state.spec.Target != "" && state.spec.Target != target {
			continue
		}
		state.matched++
		if fired == nil && state.matched == state.spec.Occurrence {
			state.fired = true
			copy := state.spec
			fired = &copy
		}
	}
	return fired
}

func (injector *FailureInjector) AssertInjected() error {
	if injector == nil {
		return fmt.Errorf("failure injector is required")
	}
	injector.mu.Lock()
	defer injector.mu.Unlock()
	for _, state := range injector.states {
		if !state.fired {
			return fmt.Errorf("failure %s matched %d calls but was not injected", state.spec.ID, state.matched)
		}
	}
	return nil
}

func (injector *FailureInjector) InjectionResults(recovered bool) []FailureInjectionResult {
	if injector == nil {
		return nil
	}
	injector.mu.Lock()
	defer injector.mu.Unlock()
	results := make([]FailureInjectionResult, 0, len(injector.states))
	for _, state := range injector.states {
		results = append(results, FailureInjectionResult{ID: state.spec.ID, Injected: state.fired, Recovered: state.fired && recovered})
	}
	return results
}

type FailureInjectingModel struct {
	base         agentsdk.ConversationModel
	agent        agentsdk.ConversationAgentModel
	capabilities agentsdk.ConversationModelCapabilitiesProvider
	sizer        agentsdk.ConversationStepInputSizer
	limiter      agentsdk.ConversationModelOutputLimiter
	injector     *FailureInjector
}

func NewFailureInjectingModel(base agentsdk.ConversationModel, injector *FailureInjector) (*FailureInjectingModel, error) {
	if base == nil || injector == nil {
		return nil, fmt.Errorf("failure-injecting model requires a base model and injector")
	}
	agent, agentOK := base.(agentsdk.ConversationAgentModel)
	capabilities, capabilitiesOK := base.(agentsdk.ConversationModelCapabilitiesProvider)
	sizer, sizerOK := base.(agentsdk.ConversationStepInputSizer)
	limiter, limiterOK := base.(agentsdk.ConversationModelOutputLimiter)
	if !agentOK || !capabilitiesOK || !sizerOK || !limiterOK {
		return nil, fmt.Errorf("failure-injecting model requires the complete evaluation model boundary")
	}
	return &FailureInjectingModel{base: base, agent: agent, capabilities: capabilities, sizer: sizer, limiter: limiter, injector: injector}, nil
}

func (model *FailureInjectingModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.agent.ConversationModelIdentity()
}

func (model *FailureInjectingModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return model.capabilities.ConversationModelCapabilities()
}

func (model *FailureInjectingModel) ConversationModelDefaultReasoningEffort() string {
	return model.capabilities.ConversationModelDefaultReasoningEffort()
}

func (model *FailureInjectingModel) ConversationModelMaxOutputTokens() int {
	return model.limiter.ConversationModelMaxOutputTokens()
}

func (model *FailureInjectingModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	return model.sizer.ConversationStepInputBytes(request)
}

func (model *FailureInjectingModel) GenerateConversation(ctx context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	if spec := model.injector.before(FailureStageModelGenerate, request.Purpose); spec != nil {
		return agentsdk.ConversationModelResult{}, newInjectedModelFailure(*spec)
	}
	return model.base.GenerateConversation(ctx, request)
}

func (model *FailureInjectingModel) StreamConversationStep(ctx context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	if spec := model.injector.before(FailureStageModelStep, request.IdempotencyKey); spec != nil {
		return agentsdk.ConversationStepResult{}, newInjectedModelFailure(*spec)
	}
	return model.agent.StreamConversationStep(ctx, request, emit)
}

type injectedModelFailure struct {
	id      string
	details agentsdk.ConversationModelFailureDetails
}

func newInjectedModelFailure(spec FailureSpec) error {
	return &injectedModelFailure{id: spec.ID, details: agentsdk.ConversationModelFailureDetails{
		Retryable: spec.Retryable, RetryAfter: time.Duration(spec.RetryAfterMilliseconds) * time.Millisecond, ErrorCode: spec.ErrorCode,
	}}
}

func (failure *injectedModelFailure) Error() string {
	return "injected model failure " + failure.id + ": " + failure.details.ErrorCode
}

func (failure *injectedModelFailure) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return failure.details
}

type FailureInjectingToolHost struct {
	base     agentsdk.ConversationToolHost
	injector *FailureInjector
}

func NewFailureInjectingToolHost(base agentsdk.ConversationToolHost, injector *FailureInjector) (*FailureInjectingToolHost, error) {
	if base == nil || injector == nil {
		return nil, fmt.Errorf("failure-injecting tool host requires a base host and injector")
	}
	return &FailureInjectingToolHost{base: base, injector: injector}, nil
}

func (host *FailureInjectingToolHost) ConversationTools(ctx context.Context, authority agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	if spec := host.injector.before(FailureStageToolCatalog, ""); spec != nil {
		return nil, newInjectedToolFailure(*spec)
	}
	return host.base.ConversationTools(ctx, authority)
}

func (host *FailureInjectingToolHost) AuthorizeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	if spec := host.injector.before(FailureStageToolAuthorize, request.Call.ID); spec != nil {
		return agentsdk.ConversationToolAuthorization{}, newInjectedToolFailure(*spec)
	}
	return host.base.AuthorizeConversationTool(ctx, request)
}

func (host *FailureInjectingToolHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	if spec := host.injector.before(FailureStageToolInvoke, request.Call.ID); spec != nil {
		return agentsdk.ConversationToolResult{}, newInjectedToolFailure(*spec)
	}
	return host.base.InvokeConversationTool(ctx, request)
}

func (host *FailureInjectingToolHost) ReconcileConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	if spec := host.injector.before(FailureStageToolReconcile, request.Call.ID); spec != nil {
		return agentsdk.ConversationToolResult{}, newInjectedToolFailure(*spec)
	}
	return host.base.ReconcileConversationTool(ctx, request)
}

func newInjectedToolFailure(spec FailureSpec) error {
	class := agentsdk.ErrorClassUnavailable
	if spec.ErrorClass != "" {
		class = agentsdk.ErrorClass(spec.ErrorClass)
	}
	return &agentsdk.Error{Class: class, Code: spec.ErrorCode, Message: "injected tool failure " + spec.ID, Retryable: spec.Retryable}
}
