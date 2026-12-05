package agent

import (
	"strings"
	"testing"

	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
)

func TestConversationStoreRequiresAssemblyBoundHarnessProjectors(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := NewConversationStore(store)
	if err := repository.Ready(t.Context()); err == nil || !strings.Contains(err.Error(), "projection registry is not bound") {
		t.Fatalf("bare Conversation Store did not fail closed: %v", err)
	}
	projectors, err := ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatal(err)
	}
	if err = repository.Ready(t.Context()); err != nil {
		t.Fatalf("assembled Conversation Store is not ready: %v", err)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Fatalf("Conversation projector registry was mutable after startup: %v", err)
	}
}

func TestTaskStoreRequiresAssemblyBoundHarnessProjectors(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := NewAgentTaskRunStore(store)
	if _, _, err := repository.LoadCommittedState(t.Context(), enterprisetask.RunNamespace, "tenant", harness.RunID("missing")); err == nil || !strings.Contains(err.Error(), "commit store is unavailable") {
		t.Fatalf("bare Task Store did not fail closed: %v", err)
	}
	projectors, err := TaskHarnessProjectionHandlers(repository)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatal(err)
	}
	if _, found, loadErr := repository.LoadCommittedState(t.Context(), enterprisetask.RunNamespace, "tenant", harness.RunID("missing")); loadErr != nil || found {
		t.Fatalf("assembled Task Store lookup = found %v, err %v", found, loadErr)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Fatalf("Task projector registry was mutable after startup: %v", err)
	}
}
