package application

import (
	"context"
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

type applicationLifecycleExtension struct {
	definition agentsdk.ConversationLifecycleExtensionDefinition
	decision   agentsdk.ConversationLifecycleDecision
	err        error
	panicValue any
	handle     func(agentsdk.ConversationLifecycleEvent)
}

func (e *applicationLifecycleExtension) ConversationLifecycleDefinition() agentsdk.ConversationLifecycleExtensionDefinition {
	return e.definition
}

func (e *applicationLifecycleExtension) HandleConversationLifecycle(_ context.Context, event agentsdk.ConversationLifecycleEvent) (agentsdk.ConversationLifecycleDecision, error) {
	if e.panicValue != nil {
		panic(e.panicValue)
	}
	if e.handle != nil {
		e.handle(event)
	}
	return e.decision, e.err
}

func applicationLifecycleDefinition(key string, order int, kind, failure string, stages ...agentsdk.ConversationLifecycleStage) agentsdk.ConversationLifecycleExtensionDefinition {
	return agentsdk.ConversationLifecycleExtensionDefinition{Key: key, Version: "1", ConfigurationVersion: "config-1", Order: order, Kind: kind, FailureMode: failure, Stages: stages}
}

func applicationLifecyclePolicy(extension agentsdk.ConversationLifecycleExtension) ConversationLifecyclePolicyRegistration {
	return ConversationLifecyclePolicyRegistration{Extension: extension, Criticality: harness.ExtensionCriticalityCritical, Determinism: harness.ExtensionDeterministic}
}

func applicationLifecycleObserver(extension agentsdk.ConversationLifecycleExtension, determinism harness.ExtensionDeterminism) ConversationLifecycleObserverRegistration {
	return ConversationLifecycleObserverRegistration{Extension: extension, Criticality: harness.ExtensionCriticalityNonCritical, Determinism: determinism}
}

func TestConversationLifecycleEmitsQueuedTaskTerminalEvent(t *testing.T) {
	var received agentsdk.ConversationLifecycleEvent
	observer := &applicationLifecycleExtension{
		definition: applicationLifecycleDefinition("task-observer", 1, agentsdk.ConversationLifecycleKindObserver, agentsdk.ConversationLifecycleFailureContinue, agentsdk.ConversationLifecycleTaskFinished),
		handle:     func(event agentsdk.ConversationLifecycleEvent) { received = event },
	}
	policies, observers, manifest, err := prepareConversationLifecycle(nil, []ConversationLifecycleObserverRegistration{applicationLifecycleObserver(observer, harness.ExtensionIdempotent)})
	if err != nil {
		t.Fatal(err)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{lifecyclePolicies: policies, lifecycleObservers: observers, lifecycleManifest: manifest, lifecycleDiagnostics: newConversationLifecycleDiagnosticQueue(8)}})
	task := agentsdk.ConversationTask{ID: "task-one", Status: agentsdk.ConversationTaskStatusCancelled, SourceConversationID: "conversation-one", Lifecycle: cloneConversationLifecycleManifest(manifest)}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	service.dispatchConversationQueuedTaskFinishedLifecycle(t.Context(), task, authority)
	if received.Stage != agentsdk.ConversationLifecycleTaskFinished || received.TaskID != task.ID || received.ConversationID != task.SourceConversationID || received.Outcome == nil || received.Outcome.Status != agentsdk.ConversationTaskStatusCancelled || received.EventID == "" {
		t.Fatalf("task terminal event missing: %+v", received)
	}
}

func TestPrepareConversationLifecycleSeparatesRolesAndFreezesContracts(t *testing.T) {
	late := &applicationLifecycleExtension{definition: applicationLifecycleDefinition("late", 20, agentsdk.ConversationLifecycleKindObserver, agentsdk.ConversationLifecycleFailureContinue, agentsdk.ConversationLifecycleModelCompleted)}
	early := &applicationLifecycleExtension{definition: applicationLifecycleDefinition("early", 10, agentsdk.ConversationLifecycleKindPolicy, agentsdk.ConversationLifecycleFailureFailClosed, agentsdk.ConversationLifecycleContextAssembling)}
	policies, observers, manifest, err := prepareConversationLifecycle(
		[]ConversationLifecyclePolicyRegistration{applicationLifecyclePolicy(early)},
		[]ConversationLifecycleObserverRegistration{applicationLifecycleObserver(late, harness.ExtensionIdempotent)},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(policies) != 1 || len(observers) != 1 || manifest == nil || manifest.ContractVersion != agentsdk.ConversationLifecycleContractVersion || manifest.Digest == "" || manifest.Extensions[0].Key != "early" || manifest.Extensions[1].Key != "late" || manifest.Extensions[0].ConfigurationVersion != "config-1" {
		t.Fatalf("lifecycle manifest was not canonical: %+v", manifest)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{lifecyclePolicies: policies, lifecycleObservers: observers, lifecycleManifest: manifest, lifecycleDiagnostics: newConversationLifecycleDiagnosticQueue(8)}})
	if err = service.selectConversationLifecycle(cloneConversationLifecycleManifest(manifest)); err != nil {
		t.Fatal(err)
	}
	changed := cloneConversationLifecycleManifest(manifest)
	changed.Extensions[0].ConfigurationVersion = "config-2"
	if err = service.selectConversationLifecycle(changed); err == nil {
		t.Fatal("changed lifecycle configuration was accepted")
	}

	_, _, deterministicManifest, err := prepareConversationLifecycle(nil, []ConversationLifecycleObserverRegistration{applicationLifecycleObserver(late, harness.ExtensionDeterministic)})
	if err != nil {
		t.Fatal(err)
	}
	_, _, idempotentManifest, err := prepareConversationLifecycle(nil, []ConversationLifecycleObserverRegistration{applicationLifecycleObserver(late, harness.ExtensionIdempotent)})
	if err != nil {
		t.Fatal(err)
	}
	if deterministicManifest.Digest == idempotentManifest.Digest {
		t.Fatal("Observer determinism was not frozen into the manifest digest")
	}
}

func TestConversationLifecycleValidatesRoleAndDecisionBoundaries(t *testing.T) {
	invalidTerminal := &applicationLifecycleExtension{definition: applicationLifecycleDefinition("terminal", 1, agentsdk.ConversationLifecycleKindPolicy, agentsdk.ConversationLifecycleFailureFailClosed, agentsdk.ConversationLifecycleRunFinished)}
	if _, _, _, err := prepareConversationLifecycle([]ConversationLifecyclePolicyRegistration{applicationLifecyclePolicy(invalidTerminal)}, nil); err == nil {
		t.Fatal("post-effect stage was accepted for a Policy")
	}
	invalidObserverStage := &applicationLifecycleExtension{definition: applicationLifecycleDefinition("pre-effect-observer", 1, agentsdk.ConversationLifecycleKindObserver, agentsdk.ConversationLifecycleFailureContinue, agentsdk.ConversationLifecycleToolBefore)}
	if _, _, _, err := prepareConversationLifecycle(nil, []ConversationLifecycleObserverRegistration{applicationLifecycleObserver(invalidObserverStage, harness.ExtensionIdempotent)}); err == nil {
		t.Fatal("pre-effect stage was accepted for an Observer")
	}
	criticalObserver := &applicationLifecycleExtension{definition: applicationLifecycleDefinition("critical-observer", 1, agentsdk.ConversationLifecycleKindObserver, agentsdk.ConversationLifecycleFailureContinue, agentsdk.ConversationLifecycleModelCompleted)}
	if _, _, _, err := prepareConversationLifecycle(nil, []ConversationLifecycleObserverRegistration{{Extension: criticalObserver, Criticality: harness.ExtensionCriticalityCritical, Determinism: harness.ExtensionIdempotent}}); err == nil {
		t.Fatal("critical work was accepted as a diagnostic lifecycle Observer")
	}

	planner := &applicationLifecycleExtension{
		definition: applicationLifecycleDefinition("planner", 1, agentsdk.ConversationLifecycleKindPolicy, agentsdk.ConversationLifecycleFailureFailClosed, agentsdk.ConversationLifecycleContextAssembling),
		decision:   agentsdk.ConversationLifecycleDecision{PlanningInstructions: []string{"expand trusted prompt"}},
	}
	policies, observers, manifest, err := prepareConversationLifecycle([]ConversationLifecyclePolicyRegistration{applicationLifecyclePolicy(planner)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{lifecyclePolicies: policies, lifecycleObservers: observers, lifecycleManifest: manifest, lifecycleDiagnostics: newConversationLifecycleDiagnosticQueue(8)}})
	if _, err = service.evaluateConversationLifecyclePolicies(t.Context(), agentsdk.ConversationLifecycleEvent{Stage: agentsdk.ConversationLifecycleContextAssembling}); err == nil || err.Error() != "agent.conversation.lifecycle_extension_failed" {
		t.Fatalf("prompt-expanding Policy was accepted or leaked detail: %v", err)
	}

	failing := &applicationLifecycleExtension{
		definition: applicationLifecycleDefinition("policy", 1, agentsdk.ConversationLifecycleKindPolicy, agentsdk.ConversationLifecycleFailureFailClosed, agentsdk.ConversationLifecycleInputAdmitting),
		err:        errors.New("secret policy detail"),
	}
	policies, observers, manifest, err = prepareConversationLifecycle([]ConversationLifecyclePolicyRegistration{applicationLifecyclePolicy(failing)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service = bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{lifecyclePolicies: policies, lifecycleObservers: observers, lifecycleManifest: manifest, lifecycleDiagnostics: newConversationLifecycleDiagnosticQueue(8)}})
	if _, err = service.evaluateConversationLifecyclePolicies(t.Context(), agentsdk.ConversationLifecycleEvent{Stage: agentsdk.ConversationLifecycleInputAdmitting}); err == nil || err.Error() != "agent.conversation.lifecycle_extension_failed" {
		t.Fatalf("private extension error leaked or did not fail closed: %v", err)
	}
}

func TestConversationLifecycleObserverFailureIsSanitizedAndCannotReturnDecision(t *testing.T) {
	observer := &applicationLifecycleExtension{
		definition: applicationLifecycleDefinition("observer", 1, agentsdk.ConversationLifecycleKindObserver, agentsdk.ConversationLifecycleFailureContinue, agentsdk.ConversationLifecycleModelCompleted),
		decision:   agentsdk.ConversationLifecycleDecision{ContextLimitBytes: 4096},
	}
	_, observers, manifest, err := prepareConversationLifecycle(nil, []ConversationLifecycleObserverRegistration{applicationLifecycleObserver(observer, harness.ExtensionIdempotent)})
	if err != nil {
		t.Fatal(err)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{lifecycleObservers: observers, lifecycleManifest: manifest, lifecycleDiagnostics: newConversationLifecycleDiagnosticQueue(8)}})
	service.observeConversationLifecycle(t.Context(), agentsdk.ConversationLifecycleEvent{Stage: agentsdk.ConversationLifecycleModelCompleted})
	diagnostics := service.lifecycleDiagnostics.snapshot()
	if len(diagnostics) != 1 || diagnostics[0].ExtensionKey != "observer" || diagnostics[0].Code != "observer_failed" || diagnostics[0].Stage != agentsdk.ConversationLifecycleModelCompleted {
		t.Fatalf("Observer decision was not converted into a sanitized diagnostic: %+v", diagnostics)
	}

	observer.decision = agentsdk.ConversationLifecycleDecision{}
	observer.panicValue = "private model response"
	service.observeConversationLifecycle(t.Context(), agentsdk.ConversationLifecycleEvent{Stage: agentsdk.ConversationLifecycleModelCompleted})
	diagnostics = service.lifecycleDiagnostics.snapshot()
	if len(diagnostics) != 2 || diagnostics[1].Code != "observer_failed" {
		t.Fatalf("Observer panic was not isolated: %+v", diagnostics)
	}
}
