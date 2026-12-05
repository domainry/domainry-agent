package application

import (
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type modelAdmissionClockFixture struct{ now time.Time }

func (clock *modelAdmissionClockFixture) Now() time.Time { return clock.now }

type modelAdmissionFailureFixture struct {
	retryAfter time.Duration
}

func (failure modelAdmissionFailureFixture) Error() string { return "provider unavailable" }
func (failure modelAdmissionFailureFixture) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return agentsdk.ConversationModelFailureDetails{Retryable: true, RetryAfter: failure.retryAfter, ErrorCode: "provider_unavailable"}
}

func modelAdmissionRegistryFixture(t *testing.T, resources map[string]ConversationModelResourcePolicy) *conversationModelRegistry {
	t.Helper()
	models := make(map[string]agentsdk.ConversationModel, len(resources))
	for key := range resources {
		models[key] = &capabilityTestModel{identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: key, Fingerprint: key + "-v1"}}
	}
	registry, err := compileConversationModelRegistryWithResources(nil, nil, models, nil, nil, resources, 4)
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func TestConversationModelAdmissionIsolatesConcurrencyByModel(t *testing.T) {
	policy := ConversationModelResourcePolicy{MaxConcurrent: 1, CircuitFailureThreshold: 2, CircuitOpenDuration: time.Second}
	registry := modelAdmissionRegistryFixture(t, map[string]ConversationModelResourcePolicy{"first": policy, "second": policy})
	clock := &modelAdmissionClockFixture{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	controller, err := newConversationModelAdmissionController(registry, clock)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := registry.registration("first")
	second, _ := registry.registration("second")
	permit, err := controller.begin(first.control)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = controller.begin(first.control); err == nil {
		t.Fatal("same-model concurrency limit was not enforced")
	} else {
		var details agentsdk.ConversationModelFailureProvider
		var admission interface{ ModelInvocationStarted() bool }
		if !errors.As(err, &details) || details.ConversationModelFailureDetails().RetryAfter <= 0 || !errors.As(err, &admission) || admission.ModelInvocationStarted() {
			t.Fatalf("capacity rejection lost typed retry metadata: %v", err)
		}
	}
	other, err := controller.begin(second.control)
	if err != nil {
		t.Fatalf("one model exhausted another model's capacity: %v", err)
	}
	permit.complete(nil)
	other.complete(nil)
}

func TestConversationModelAdmissionSharesCapacityAcrossAliasesOfSameProviderModel(t *testing.T) {
	identity := agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "shared", Fingerprint: "shared-v1"}
	models := map[string]agentsdk.ConversationModel{
		"first":  &capabilityTestModel{identity: identity},
		"second": &capabilityTestModel{identity: identity},
	}
	policy := ConversationModelResourcePolicy{MaxConcurrent: 1, CircuitFailureThreshold: 2, CircuitOpenDuration: time.Second}
	registry, err := compileConversationModelRegistryWithResources(nil, nil, models, nil, nil, map[string]ConversationModelResourcePolicy{"first": policy, "second": policy}, 4)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := newConversationModelAdmissionController(registry, &modelAdmissionClockFixture{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := registry.registration("first")
	second, _ := registry.registration("second")
	permit, err := controller.begin(first.control)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = controller.begin(second.control); err == nil {
		t.Fatal("aliases of the same provider/model bypassed their shared capacity")
	}
	permit.complete(nil)
}

func TestConversationModelAdmissionTracksRateRetryAfterAndCircuit(t *testing.T) {
	policy := ConversationModelResourcePolicy{MaxConcurrent: 2, RequestsPerMinute: 2, CircuitFailureThreshold: 2, CircuitOpenDuration: 10 * time.Second}
	registry := modelAdmissionRegistryFixture(t, map[string]ConversationModelResourcePolicy{"reasoner": policy})
	clock := &modelAdmissionClockFixture{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	controller, err := newConversationModelAdmissionController(registry, clock)
	if err != nil {
		t.Fatal(err)
	}
	registration, _ := registry.registration("reasoner")
	for attempt := 0; attempt < 2; attempt++ {
		permit, beginErr := controller.begin(registration.control)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		permit.complete(modelAdmissionFailureFixture{})
	}
	if _, err = controller.begin(registration.control); err == nil {
		t.Fatal("circuit remained closed after its retryable failure threshold")
	} else {
		var details agentsdk.ConversationModelFailureProvider
		if !errors.As(err, &details) || details.ConversationModelFailureDetails().ErrorCode != "provider_unavailable" || details.ConversationModelFailureDetails().RetryAfter != 10*time.Second {
			t.Fatalf("circuit rejection=%v details=%+v", err, details)
		}
	}
	clock.now = clock.now.Add(10 * time.Second)
	if _, err = controller.begin(registration.control); err == nil {
		t.Fatal("rate window was bypassed after circuit recovery")
	} else {
		var details agentsdk.ConversationModelFailureProvider
		if !errors.As(err, &details) || details.ConversationModelFailureDetails().ErrorCode != "provider_rate_limited" || details.ConversationModelFailureDetails().RetryAfter != 50*time.Second {
			t.Fatalf("rate rejection=%v details=%+v", err, details)
		}
	}
	clock.now = clock.now.Add(50 * time.Second)
	permit, err := controller.begin(registration.control)
	if err != nil {
		t.Fatalf("new rate window remained blocked: %v", err)
	}
	permit.complete(modelAdmissionFailureFixture{retryAfter: 17 * time.Second})
	if _, err = controller.begin(registration.control); err == nil {
		t.Fatal("provider Retry-After was not observed")
	} else {
		var details agentsdk.ConversationModelFailureProvider
		if !errors.As(err, &details) || details.ConversationModelFailureDetails().RetryAfter != 17*time.Second {
			t.Fatalf("Retry-After rejection=%v details=%+v", err, details)
		}
	}
}
