package application

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/execution"
)

func TestInteractiveEffectResourceLimitsUseDeploymentCapacity(t *testing.T) {
	limits := execution.DefaultEffectResourceLimits()
	limits.Model = 17
	service := NewInteractiveExecutionService(InteractiveExecutionDependencies{EffectResourceLimits: limits})
	if service.effectLimits.Model != 17 {
		t.Fatalf("Interactive Model Effect capacity=%d want=17", service.effectLimits.Model)
	}
}

func TestInteractiveEffectResourceLimitsDefaultWhenNotConfigured(t *testing.T) {
	service := NewInteractiveExecutionService(InteractiveExecutionDependencies{})
	want := execution.DefaultEffectResourceLimits()
	if service.effectLimits != want {
		t.Fatalf("Interactive Effect limits=%+v want=%+v", service.effectLimits, want)
	}
}
