package execution

import (
	"errors"
	"fmt"
	"sync"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var ErrEffectResourceSaturated = errors.New("effect resource pool saturated")

const EffectResourceAdmissionReceiptContract = "harness.effect-resource-admission"

type EffectResourcePool = harness.EffectResourcePool

const (
	EffectResourceModel       = harness.EffectResourcePoolModel
	EffectResourceReadTool    = harness.EffectResourcePoolReadTool
	EffectResourceWriteTool   = harness.EffectResourcePoolWriteTool
	EffectResourceCode        = harness.EffectResourcePoolCode
	EffectResourceInteraction = harness.EffectResourcePoolInteraction
)

// EffectResourceLimits is compiled once with the Dispatcher. A unit is one
// external Handler group call, including a true multi-item batch, rather than
// one unit per logical Effect in that batch.
type EffectResourceLimits struct {
	Model, ReadTool, WriteTool, Code, Interaction int
}

func DefaultEffectResourceLimits() EffectResourceLimits {
	return EffectResourceLimits{Model: 4, ReadTool: 16, WriteTool: 4, Code: 2, Interaction: 8}
}

func (limits EffectResourceLimits) valid() bool {
	for _, value := range []int{limits.Model, limits.ReadTool, limits.WriteTool, limits.Code, limits.Interaction} {
		if value < 1 || value > 1024 {
			return false
		}
	}
	return true
}

func (limits EffectResourceLimits) capacity(pool EffectResourcePool) int {
	switch pool {
	case EffectResourceModel:
		return limits.Model
	case EffectResourceReadTool:
		return limits.ReadTool
	case EffectResourceWriteTool:
		return limits.WriteTool
	case EffectResourceCode:
		return limits.Code
	case EffectResourceInteraction:
		return limits.Interaction
	default:
		return 0
	}
}

type effectResourceController struct {
	mu       sync.Mutex
	limits   EffectResourceLimits
	inFlight map[EffectResourcePool]int
}

func newEffectResourceController(limits EffectResourceLimits) (*effectResourceController, error) {
	if !limits.valid() {
		return nil, fmt.Errorf("%w: resource limits", ErrEffectDispatcherInvalid)
	}
	return &effectResourceController{limits: limits, inFlight: make(map[EffectResourcePool]int, 5)}, nil
}

type effectResourcePermit struct {
	controller *effectResourceController
	pool       EffectResourcePool
	once       sync.Once
}

// acquireGroups performs admission for the whole execution plan while holding
// one short in-process lock. No Handler is called until every group has an
// admitted/rejected outcome, so a pool race cannot create an unclassified
// partial external call.
func (controller *effectResourceController) acquireGroups(descriptors []harnessports.EffectDescriptor) []*effectResourcePermit {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	permits := make([]*effectResourcePermit, len(descriptors))
	for index, descriptor := range descriptors {
		pool := effectResourcePoolFor(descriptor)
		if !pool.Valid() || controller.inFlight[pool] >= controller.limits.capacity(pool) {
			continue
		}
		controller.inFlight[pool]++
		permits[index] = &effectResourcePermit{controller: controller, pool: pool}
	}
	return permits
}

func (permit *effectResourcePermit) release() {
	if permit == nil || permit.controller == nil || !permit.pool.Valid() {
		return
	}
	permit.once.Do(func() {
		permit.controller.mu.Lock()
		defer permit.controller.mu.Unlock()
		permit.controller.inFlight[permit.pool]--
	})
}

func effectResourcePoolFor(descriptor harnessports.EffectDescriptor) EffectResourcePool {
	return descriptor.ResourcePool()
}

func newEffectResourceSaturationOutcome(effectID harness.EffectID, pool EffectResourcePool) (harnessports.EffectResult, error, error) {
	failure, err := harness.NewEffectFailure(harness.FailureClassRetryable, "effect_resource_"+string(pool)+"_saturated")
	if err != nil {
		return harnessports.EffectResult{}, nil, fmt.Errorf("build Effect resource saturation failure: %w", err)
	}
	receipt, err := harness.FreezeInputSnapshot(EffectResourceAdmissionReceiptContract, 1, map[string]any{
		"effect_id": effectID, "resource_pool": pool, "failure_code": failure.Code(),
	})
	if err != nil {
		return harnessports.EffectResult{}, nil, fmt.Errorf("build Effect resource saturation receipt: %w", err)
	}
	result, err := harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
		Outcome: harness.EffectOutcomeFailed, Receipt: receipt, Failure: &failure,
	})
	if err != nil {
		return harnessports.EffectResult{}, nil, fmt.Errorf("build Effect resource saturation result: %w", err)
	}
	cause := fmt.Errorf("%w: %s", ErrEffectResourceSaturated, pool)
	classified, err := harnessports.NewClassifiedEffectError(harness.EffectOutcomeFailed, failure, cause)
	if err != nil {
		return harnessports.EffectResult{}, nil, fmt.Errorf("classify Effect resource saturation: %w", err)
	}
	return result, classified, nil
}
