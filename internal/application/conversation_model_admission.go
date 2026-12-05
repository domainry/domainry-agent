package application

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

type conversationModelAdmissionClock interface{ Now() time.Time }
type conversationModelWallClock struct{}

func (conversationModelWallClock) Now() time.Time { return time.Now().UTC() }

type conversationModelAdmissionState struct {
	policy              enterpriseconversation.ModelResourcePolicy
	inFlight            int
	windowStartedAt     time.Time
	windowRequests      int
	consecutiveFailures int
	blockedUntil        time.Time
}

// conversationModelAdmissionController isolates transient provider capacity
// and health per compiled model key. It never sleeps while holding a Run lease:
// rejected admission returns Retry-After to the durable retry scheduler.
type conversationModelAdmissionController struct {
	mu     sync.Mutex
	clock  conversationModelAdmissionClock
	models map[string]*conversationModelAdmissionState
	routes map[string]string
}

func newConversationModelAdmissionController(registry *conversationModelRegistry, clock conversationModelAdmissionClock) (*conversationModelAdmissionController, error) {
	if registry == nil {
		return nil, fmt.Errorf("Conversation Model admission requires a compiled registry")
	}
	if clock == nil {
		clock = conversationModelWallClock{}
	}
	models := make(map[string]*conversationModelAdmissionState, len(registry.keys))
	routes := make(map[string]string, len(registry.keys))
	for _, key := range registry.keys {
		registration, ok := registry.registration(key)
		if !ok || !registration.control.Resources.Valid() {
			return nil, fmt.Errorf("Conversation Model %q has an invalid resource policy", key)
		}
		resourceClass := registration.control.ResourceClass
		if existing := models[resourceClass]; existing != nil {
			if existing.policy != registration.control.Resources {
				return nil, fmt.Errorf("Conversation Model resource class %q has conflicting policies", resourceClass)
			}
		} else {
			models[resourceClass] = &conversationModelAdmissionState{policy: registration.control.Resources}
		}
		routes[key] = resourceClass
	}
	return &conversationModelAdmissionController{clock: clock, models: models, routes: routes}, nil
}

type conversationModelAdmissionError struct {
	code       string
	retryAfter time.Duration
}

func (failure *conversationModelAdmissionError) Error() string {
	return "Conversation Model admission rejected: " + failure.code
}

func (failure *conversationModelAdmissionError) Unwrap() error {
	class := agentsdk.ErrorClassRateLimited
	if failure.code == "provider_unavailable" {
		class = agentsdk.ErrorClassUnavailable
	}
	return &agentsdk.Error{Class: class, Code: "agent.conversation." + failure.code, Retryable: true}
}

func (failure *conversationModelAdmissionError) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return agentsdk.ConversationModelFailureDetails{
		Retryable: true, RetryAfter: failure.retryAfter, ErrorCode: failure.code,
		Usage: map[string]any{"input_tokens": int64(0), "output_tokens": int64(0)},
	}
}

func (*conversationModelAdmissionError) ModelInvocationStarted() bool { return false }

type conversationModelPermit struct {
	once       sync.Once
	controller *conversationModelAdmissionController
	key        string
}

func (controller *conversationModelAdmissionController) begin(control enterpriseconversation.ModelControlDescriptor) (*conversationModelPermit, error) {
	if controller == nil || !control.Valid() {
		return nil, fmt.Errorf("Conversation Model admission controller is unavailable")
	}
	now := controller.clock.Now().UTC()
	controller.mu.Lock()
	defer controller.mu.Unlock()
	state := controller.models[control.ResourceClass]
	if controller.routes[control.Model.Key] != control.ResourceClass || state == nil || state.policy != control.Resources {
		return nil, fmt.Errorf("Conversation Model admission descriptor changed")
	}
	if now.Before(state.blockedUntil) {
		return nil, &conversationModelAdmissionError{code: "provider_unavailable", retryAfter: positiveModelRetryAfter(state.blockedUntil.Sub(now))}
	}
	if state.policy.RequestsPerMinute > 0 {
		if state.windowStartedAt.IsZero() || !now.Before(state.windowStartedAt.Add(time.Minute)) {
			state.windowStartedAt, state.windowRequests = now, 0
		}
		if state.windowRequests >= state.policy.RequestsPerMinute {
			return nil, &conversationModelAdmissionError{code: "provider_rate_limited", retryAfter: positiveModelRetryAfter(state.windowStartedAt.Add(time.Minute).Sub(now))}
		}
	}
	if state.inFlight >= state.policy.MaxConcurrent {
		return nil, &conversationModelAdmissionError{code: "provider_rate_limited", retryAfter: 100 * time.Millisecond}
	}
	state.inFlight++
	if state.policy.RequestsPerMinute > 0 {
		state.windowRequests++
	}
	return &conversationModelPermit{controller: controller, key: control.ResourceClass}, nil
}

func (controller *conversationModelAdmissionController) ready(key string) bool {
	if controller == nil {
		return false
	}
	now := controller.clock.Now().UTC()
	controller.mu.Lock()
	defer controller.mu.Unlock()
	state := controller.models[controller.routes[key]]
	return state != nil && !now.Before(state.blockedUntil)
}

func (controller *conversationModelAdmissionController) selectable(control enterpriseconversation.ModelControlDescriptor) bool {
	if controller == nil || !control.Valid() {
		return false
	}
	now := controller.clock.Now().UTC()
	controller.mu.Lock()
	defer controller.mu.Unlock()
	state := controller.models[control.ResourceClass]
	if controller.routes[control.Model.Key] != control.ResourceClass || state == nil || state.policy != control.Resources || now.Before(state.blockedUntil) || state.inFlight >= state.policy.MaxConcurrent {
		return false
	}
	if state.policy.RequestsPerMinute == 0 || state.windowStartedAt.IsZero() || !now.Before(state.windowStartedAt.Add(time.Minute)) {
		return true
	}
	return state.windowRequests < state.policy.RequestsPerMinute
}

func positiveModelRetryAfter(value time.Duration) time.Duration {
	if value < time.Millisecond {
		return time.Millisecond
	}
	if value > time.Hour {
		return time.Hour
	}
	return value
}

func (permit *conversationModelPermit) complete(cause error) {
	if permit == nil || permit.controller == nil {
		return
	}
	permit.once.Do(func() {
		controller := permit.controller
		now := controller.clock.Now().UTC()
		controller.mu.Lock()
		defer controller.mu.Unlock()
		state := controller.models[permit.key]
		if state == nil {
			return
		}
		if state.inFlight > 0 {
			state.inFlight--
		}
		if cause == nil {
			state.consecutiveFailures = 0
			return
		}
		if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
			return
		}
		retryable, retryAfter := conversationModelRetryObservation(cause)
		if retryAfter > 0 {
			until := now.Add(positiveModelRetryAfter(retryAfter))
			if until.After(state.blockedUntil) {
				state.blockedUntil = until
			}
		}
		if !retryable {
			state.consecutiveFailures = 0
			return
		}
		state.consecutiveFailures++
		if state.consecutiveFailures >= state.policy.CircuitFailureThreshold {
			until := now.Add(time.Duration(state.policy.CircuitOpenMilliseconds) * time.Millisecond)
			if until.After(state.blockedUntil) {
				state.blockedUntil = until
			}
		}
	})
}

func conversationModelRetryObservation(cause error) (bool, time.Duration) {
	var provider agentsdk.ConversationModelFailureProvider
	if errors.As(cause, &provider) {
		details := provider.ConversationModelFailureDetails()
		return details.Retryable, details.RetryAfter
	}
	var coded *agentsdk.Error
	if errors.As(cause, &coded) {
		return coded.Retryable || coded.Class == agentsdk.ErrorClassUnavailable || coded.Class == agentsdk.ErrorClassRateLimited, 0
	}
	return false, 0
}

func withConversationModelPermit[T any](controller *conversationModelAdmissionController, control enterpriseconversation.ModelControlDescriptor, invoke func() (T, error)) (out T, err error) {
	permit, err := controller.begin(control)
	if err != nil {
		return out, err
	}
	defer func() { permit.complete(err) }()
	return invoke()
}
