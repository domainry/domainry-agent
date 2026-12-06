package application

import (
	"errors"
	"slices"
	"strings"
	"testing"

	persistence "github.com/domainry/domainry-agent-sdk/persistence"
)

type conversationBaseCapabilityProbe struct {
	persistence.ConversationRepository
}

type conversationArtifactCapabilityProbe struct {
	persistence.ConversationRepository
	persistence.ConversationArtifactRepository
}

type conversationSourceReleaseCapabilityProbe struct {
	persistence.ConversationRepository
	persistence.ConversationSourceReleaseRepository
}

type conversationExecutionReadCapabilityProbe struct {
	persistence.ConversationRepository
	persistence.ConversationExecutionReadRepository
}

type conversationTaskReadCapabilityProbe struct {
	persistence.ConversationRepository
	persistence.ConversationTaskReadRepository
}

type conversationTaskCompletionCapabilityProbe struct {
	persistence.ConversationRepository
	persistence.ConversationTaskCompletionRepository
}

func TestCompileConversationRepositoryPortsRejectsTypedNil(t *testing.T) {
	var probe *conversationBaseCapabilityProbe
	var repo persistence.ConversationRepository = probe

	_, err := compileConversationRepositoryPorts(repo, false)
	if !errors.Is(err, errConversationRepositoryPortsInvalid) {
		t.Fatalf("typed-nil repository error = %v, want %v", err, errConversationRepositoryPortsInvalid)
	}
}

func TestCompileConversationRepositoryPortsReportsAllRequiredCapabilities(t *testing.T) {
	repo := &conversationBaseCapabilityProbe{}
	_, err := compileConversationRepositoryPorts(repo, true)
	if !errors.Is(err, errConversationRepositoryPortsInvalid) {
		t.Fatalf("required capability error = %v, want %v", err, errConversationRepositoryPortsInvalid)
	}
	for _, capability := range []string{
		"run:v1",
		"commit-decision:v1",
		"prepared-effect-batch:v1",
		"run-progress-batch:v1",
	} {
		if !strings.Contains(err.Error(), "required capability "+capability+" is missing") {
			t.Errorf("required capability diagnostics omitted %s: %v", capability, err)
		}
	}
	if !strings.Contains(err.Error(), "conversation-base:v1 requires conversation-record-batch:v1") {
		t.Errorf("required capability diagnostics omitted Conversation record batch: %v", err)
	}
}

func TestCompileConversationRepositoryPortsRequiresArtifactRecordBatch(t *testing.T) {
	_, err := compileConversationRepositoryPorts(&conversationArtifactCapabilityProbe{}, true)
	if !errors.Is(err, errConversationRepositoryPortsInvalid) || !strings.Contains(err.Error(), "artifact:v1 requires artifact-record-batch:v1") {
		t.Fatalf("Artifact batch capability error=%v", err)
	}
}

func TestCompileConversationRepositoryPortsRequiresSourceReleaseBatch(t *testing.T) {
	_, err := compileConversationRepositoryPorts(&conversationSourceReleaseCapabilityProbe{}, true)
	if !errors.Is(err, errConversationRepositoryPortsInvalid) || !strings.Contains(err.Error(), "source-release:v1 requires source-release-batch:v1") {
		t.Fatalf("Source release batch capability error=%v", err)
	}
}

func TestCompileConversationRepositoryPortsRequiresExecutionCallBatch(t *testing.T) {
	_, err := compileConversationRepositoryPorts(&conversationExecutionReadCapabilityProbe{}, true)
	if !errors.Is(err, errConversationRepositoryPortsInvalid) || !strings.Contains(err.Error(), "execution-read:v1 requires execution-call-batch:v1") {
		t.Fatalf("Execution call batch capability error=%v", err)
	}
}

func TestCompileConversationRepositoryPortsRequiresTaskReadBatch(t *testing.T) {
	_, err := compileConversationRepositoryPorts(&conversationTaskReadCapabilityProbe{}, true)
	if !errors.Is(err, errConversationRepositoryPortsInvalid) || !strings.Contains(err.Error(), "task-read:v1 requires task-read-batch:v1") {
		t.Fatalf("Task read batch capability error=%v", err)
	}
}

func TestCompileConversationRepositoryPortsRequiresTaskCompletionReadBatch(t *testing.T) {
	_, err := compileConversationRepositoryPorts(&conversationTaskCompletionCapabilityProbe{}, true)
	if !errors.Is(err, errConversationRepositoryPortsInvalid) || !strings.Contains(err.Error(), "task-completion:v1 requires task-completion-read-batch:v1") {
		t.Fatalf("Task completion read batch capability error=%v", err)
	}
}

func TestConversationRepositoryCapabilityDescriptorIsStableAndReadOnly(t *testing.T) {
	repo := &conversationBaseCapabilityProbe{}
	first, err := compileConversationRepositoryPorts(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := compileConversationRepositoryPorts(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if first.capabilities.Digest() != second.capabilities.Digest() || !first.capabilities.Digest().Valid() {
		t.Fatalf("capability digest is not deterministic: first=%q second=%q", first.capabilities.Digest(), second.capabilities.Digest())
	}
	names := first.capabilities.Names()
	if !slices.Equal(names, []string{"conversation-base:v1", "memory-management:v1"}) {
		t.Fatalf("capability names = %v", names)
	}
	names[0] = "mutated"
	if got := first.capabilities.Names(); !slices.Equal(got, []string{"conversation-base:v1", "memory-management:v1"}) {
		t.Fatalf("descriptor returned mutable names: %v", got)
	}
}

func TestExecutionCapabilityValidationReportsAllMissingCapabilities(t *testing.T) {
	taskErr := compileTaskExecutionPorts(nil, nil).validateRequired(false)
	for _, capability := range []string{
		"task-runtime-validation:v1",
		"task-memory-state:v1",
		"task-provider-effect-session:v1",
		"task-current-effect-session:v1",
	} {
		if !strings.Contains(taskErr.Error(), "required capability "+capability+" is missing") {
			t.Errorf("Task diagnostics omitted %s: %v", capability, taskErr)
		}
	}

	interactiveErr := compileInteractiveExecutionPorts(nil).validateRequired()
	for _, capability := range []string{
		"interactive-run-execution:v1",
		"interactive-runtime-validation:v1",
		"interactive-model-effect-session:v1",
		"interactive-failure-state:v1",
	} {
		if !strings.Contains(interactiveErr.Error(), "required capability "+capability+" is missing") {
			t.Errorf("Interactive diagnostics omitted %s: %v", capability, interactiveErr)
		}
	}
}

func TestExecutionCapabilityDescriptorIsStableAndReadOnly(t *testing.T) {
	first := newExecutionCapabilityDescriptor([]executionCapabilityValue{
		{name: "z:v1", value: struct{}{}},
		{name: "a:v1", value: struct{}{}},
	})
	second := newExecutionCapabilityDescriptor([]executionCapabilityValue{
		{name: "a:v1", value: struct{}{}},
		{name: "z:v1", value: struct{}{}},
	})
	if first.Digest() != second.Digest() || !first.Digest().Valid() {
		t.Fatalf("execution capability digest is not deterministic: first=%q second=%q", first.Digest(), second.Digest())
	}
	names := first.Names()
	if !slices.Equal(names, []string{"a:v1", "z:v1"}) {
		t.Fatalf("execution capability names = %v", names)
	}
	names[0] = "mutated"
	if got := first.Names(); !slices.Equal(got, []string{"a:v1", "z:v1"}) {
		t.Fatalf("execution descriptor returned mutable names: %v", got)
	}
}
