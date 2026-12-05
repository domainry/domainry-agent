package application

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

// taskExecutionPorts freezes the product-facing Task state/provider abilities
// once. Runtime coordinators receive these typed ports directly and never
// rediscover interfaces after a Run has been claimed.
type taskExecutionPorts struct {
	runtimeValidation activeHarnessRuntimeValidator
	memoryState       agentpersistence.AgentTaskMemoryStateService
	providerSessions  taskProviderEffectSessionState
	currentSessions   taskCurrentEffectSessionState
	modelSnapshot     enterprisetask.ModelSnapshotProvider
	descriptor        executionCapabilityDescriptor
}

func compileTaskExecutionPorts(state agentpersistence.AgentTaskStateService, provider agentsdk.TaskRunner) taskExecutionPorts {
	ports := taskExecutionPorts{
		runtimeValidation: executionCapabilityPort[activeHarnessRuntimeValidator](state),
		memoryState:       executionCapabilityPort[agentpersistence.AgentTaskMemoryStateService](state),
		providerSessions:  executionCapabilityPort[taskProviderEffectSessionState](state),
		currentSessions:   executionCapabilityPort[taskCurrentEffectSessionState](state),
		modelSnapshot:     executionCapabilityPort[enterprisetask.ModelSnapshotProvider](provider),
	}
	ports.descriptor = newExecutionCapabilityDescriptor([]executionCapabilityValue{
		{"task-current-effect-session:v1", ports.currentSessions},
		{"task-memory-state:v1", ports.memoryState},
		{"task-model-snapshot:v1", ports.modelSnapshot},
		{"task-provider-effect-session:v1", ports.providerSessions},
		{"task-runtime-validation:v1", ports.runtimeValidation},
	})
	return ports
}

func (ports taskExecutionPorts) validateRequired(providerConfigured bool) error {
	diagnostics := make([]error, 0, 5)
	for _, required := range []executionCapabilityValue{
		{"task-runtime-validation:v1", ports.runtimeValidation},
		{"task-memory-state:v1", ports.memoryState},
		{"task-provider-effect-session:v1", ports.providerSessions},
		{"task-current-effect-session:v1", ports.currentSessions},
	} {
		if !conversationRepositoryPortPresent(required.value) {
			diagnostics = append(diagnostics, fmt.Errorf("required capability %s is missing", required.name))
		}
	}
	if providerConfigured && ports.modelSnapshot == nil {
		diagnostics = append(diagnostics, fmt.Errorf("required capability task-model-snapshot:v1 is missing"))
	}
	if len(diagnostics) == 0 {
		return nil
	}
	return errors.Join(append([]error{fmt.Errorf("Task execution capabilities invalid")}, diagnostics...)...)
}

type interactiveExecutionPorts struct {
	execution         interactiveRunExecutionState
	runtimeValidation activeHarnessRuntimeValidator
	modelSessions     interactiveModelEffectSessionState
	failures          interactiveFailureState
	descriptor        executionCapabilityDescriptor
}

func compileInteractiveExecutionPorts(state agentpersistence.AgentInteractiveStateService) interactiveExecutionPorts {
	ports := interactiveExecutionPorts{
		execution:         executionCapabilityPort[interactiveRunExecutionState](state),
		runtimeValidation: executionCapabilityPort[activeHarnessRuntimeValidator](state),
		modelSessions:     executionCapabilityPort[interactiveModelEffectSessionState](state),
		failures:          executionCapabilityPort[interactiveFailureState](state),
	}
	ports.descriptor = newExecutionCapabilityDescriptor([]executionCapabilityValue{
		{"interactive-failure-state:v1", ports.failures},
		{"interactive-model-effect-session:v1", ports.modelSessions},
		{"interactive-run-execution:v1", ports.execution},
		{"interactive-runtime-validation:v1", ports.runtimeValidation},
	})
	return ports
}

func (ports interactiveExecutionPorts) validateRequired() error {
	diagnostics := make([]error, 0, 4)
	for _, required := range []executionCapabilityValue{
		{"interactive-run-execution:v1", ports.execution},
		{"interactive-runtime-validation:v1", ports.runtimeValidation},
		{"interactive-model-effect-session:v1", ports.modelSessions},
		{"interactive-failure-state:v1", ports.failures},
	} {
		if !conversationRepositoryPortPresent(required.value) {
			diagnostics = append(diagnostics, fmt.Errorf("required capability %s is missing", required.name))
		}
	}
	if len(diagnostics) == 0 {
		return nil
	}
	return errors.Join(append([]error{fmt.Errorf("Interactive execution capabilities invalid")}, diagnostics...)...)
}

type executionCapabilityValue struct {
	name  string
	value any
}

type executionCapabilityDescriptor struct {
	names  []string
	digest agentharness.Digest
}

func newExecutionCapabilityDescriptor(values []executionCapabilityValue) executionCapabilityDescriptor {
	names := make([]string, 0, len(values))
	for _, value := range values {
		if conversationRepositoryPortPresent(value.value) {
			names = append(names, value.name)
		}
	}
	sort.Strings(names)
	return executionCapabilityDescriptor{names: names, digest: agentharness.NewDigest([]byte(strings.Join(names, "\n")))}
}

func (descriptor executionCapabilityDescriptor) Digest() agentharness.Digest {
	return descriptor.digest
}

func (descriptor executionCapabilityDescriptor) Names() []string {
	return append([]string(nil), descriptor.names...)
}

func executionCapabilityPort[T any](source any) T {
	value, _ := source.(T)
	if !conversationRepositoryPortPresent(value) {
		var zero T
		return zero
	}
	return value
}
