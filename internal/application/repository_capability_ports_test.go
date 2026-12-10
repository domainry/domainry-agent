package application

import (
	"slices"
	"strings"
	"testing"

	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
)

var _ ConversationRepositorySet = (*agentstore.ConversationStore)(nil)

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
	var repo ConversationRepositorySet

	_, err := compileConversationRepositoryPorts(repo)
	if err == nil || !strings.Contains(err.Error(), errConversationRepositoryPortsInvalid.Error()) {
		t.Fatalf("typed-nil repository error = %v, want %v", err, errConversationRepositoryPortsInvalid)
	}
}

func TestFocusedRepositoryFakesAreAdaptedOnlyByTestCompiler(t *testing.T) {
	ports := compileConversationRepositoryPortsForTest(&conversationArtifactCapabilityProbe{})
	if ports.content.artifacts == nil || ports.content.artifactRecords != nil {
		t.Fatalf("focused Artifact fake was not preserved: %+v", ports.content)
	}
	ports = compileConversationRepositoryPortsForTest(&conversationSourceReleaseCapabilityProbe{})
	if ports.sources.releases == nil || ports.sources.releaseBatch != nil {
		t.Fatalf("focused Source release fake was not preserved: %+v", ports.sources)
	}
	ports = compileConversationRepositoryPortsForTest(&conversationExecutionReadCapabilityProbe{})
	if ports.execution.read == nil || ports.execution.callBatch != nil {
		t.Fatalf("focused execution read fake was not preserved: %+v", ports.execution)
	}
	ports = compileConversationRepositoryPortsForTest(&conversationTaskReadCapabilityProbe{})
	if ports.tasks.reads == nil || ports.tasks.readBatch != nil {
		t.Fatalf("focused Task read fake was not preserved: %+v", ports.tasks)
	}
	ports = compileConversationRepositoryPortsForTest(&conversationTaskCompletionCapabilityProbe{})
	if ports.tasks.completions == nil || ports.tasks.completionReads != nil {
		t.Fatalf("focused Task completion fake was not preserved: %+v", ports.tasks)
	}
}

func TestConversationRepositoryCapabilityDescriptorIsStableAndReadOnly(t *testing.T) {
	repo := &conversationBaseCapabilityProbe{}
	first := compileConversationRepositoryPortsForTest(repo)
	second := compileConversationRepositoryPortsForTest(repo)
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
