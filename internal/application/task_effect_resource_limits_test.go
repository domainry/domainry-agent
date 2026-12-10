package application

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/execution"
)

func TestTaskEffectResourceLimitsAreBoundBeforeExecutionStarts(t *testing.T) {
	service := NewTaskExecutionService(nil, nil, "capacity-test-worker")
	limits := execution.DefaultEffectResourceLimits()
	limits.Model = 17
	if err := service.ConfigureEffectResourceLimits(limits); err != nil {
		t.Fatal(err)
	}
	if service.effectResourceLimits.Model != 17 {
		t.Fatalf("Task Model Effect capacity=%d want=17", service.effectResourceLimits.Model)
	}

	service.executionWake = func(RunExecutionLocator) {}
	limits.Model = 18
	if err := service.ConfigureEffectResourceLimits(limits); err == nil {
		t.Fatal("Task Effect resource limits changed after Run execution started")
	}
}

func TestTaskEffectResourceLimitsRejectInvalidCapacity(t *testing.T) {
	service := NewTaskExecutionService(nil, nil, "capacity-test-worker")
	limits := execution.DefaultEffectResourceLimits()
	limits.Model = 0
	if err := service.ConfigureEffectResourceLimits(limits); err == nil {
		t.Fatal("invalid Task Model Effect capacity was accepted")
	}
}
