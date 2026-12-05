package execution

import (
	"errors"
	"fmt"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrEffectPlanInvalid = errors.New("effect execution plan invalid")

type effectConflictTail struct {
	id          harness.EffectID
	handlerKey  string
	commutative bool
}

// CompileBatch freezes the Kernel-visible scheduling facts for one natural
// Effect collection. It performs no external I/O; registry resolution is a
// startup-compiled map lookup. Same non-empty conflict keys are chained in
// stable input order, while independent reads remain dependency-free.
func (dispatcher *EffectDispatcher) CompileBatch(requests []harness.EffectRequest) ([]harness.EffectRequest, error) {
	if dispatcher == nil || dispatcher.registry == nil || len(requests) == 0 {
		return nil, ErrEffectPlanInvalid
	}
	resolutions, err := dispatcher.registry.ResolveBatch(requests)
	if err != nil {
		return nil, fmt.Errorf("resolve Effect plan: %w", err)
	}
	planned := make([]harness.EffectRequest, len(requests))
	seenIDs := make(map[harness.EffectID]struct{}, len(requests))
	lastConflict := make(map[string]effectConflictTail, len(requests))
	for _, resolution := range resolutions {
		if resolution.Err != nil {
			return nil, fmt.Errorf("compile Effect %q plan: %w", resolution.Request.ID, resolution.Err)
		}
		request := resolution.Request.Clone()
		if _, exists := seenIDs[request.ID]; exists {
			return nil, fmt.Errorf("%w: duplicate Effect %q", ErrEffectPlanInvalid, request.ID)
		}
		seenIDs[request.ID] = struct{}{}
		if request.CacheIdentity != nil && !resolution.Descriptor.Cacheable() {
			return nil, fmt.Errorf("%w: Effect %q supplies cache identity to a non-cacheable Handler", ErrEffectPlanInvalid, request.ID)
		}

		mutability := resolution.Descriptor.Mutability()
		conflictKey := ""
		conflictPredecessor := harness.EffectID("")
		dependencies := []harness.EffectID(nil)
		if request.Schedule != nil {
			if request.Schedule.Mutability() != mutability {
				return nil, fmt.Errorf("%w: Effect %q mutability does not match Handler descriptor", ErrEffectPlanInvalid, request.ID)
			}
			conflictKey = request.Schedule.ConflictKey()
			conflictPredecessor = request.Schedule.ConflictPredecessor()
			dependencies = request.Schedule.Dependencies()
		}
		if mutability == harness.EffectMutabilityWrite && conflictKey == "" {
			conflictKey = strings.Join([]string{string(resolution.Descriptor.ResourcePool()), resolution.Descriptor.ResourceClass(), resolution.Descriptor.HandlerKey()}, "/")
		}
		if previous := lastConflict[conflictKey]; conflictKey != "" && previous.id != "" {
			sameVerifiedHandler := previous.handlerKey == resolution.Descriptor.HandlerKey() && previous.commutative && resolution.Descriptor.SupportsCommutativeWrite()
			if !sameVerifiedHandler {
				conflictPredecessor = previous.id
			}
		}
		schedule, scheduleErr := harness.NewEffectSchedule(harness.EffectScheduleSpec{
			Mutability: mutability, ConflictKey: conflictKey, ConflictPredecessor: conflictPredecessor, Dependencies: dependencies,
		})
		if scheduleErr != nil {
			return nil, fmt.Errorf("compile Effect %q schedule: %w", request.ID, scheduleErr)
		}
		request.Schedule = &schedule
		if conflictKey != "" {
			lastConflict[conflictKey] = effectConflictTail{id: request.ID, handlerKey: resolution.Descriptor.HandlerKey(), commutative: resolution.Descriptor.SupportsCommutativeWrite()}
		}
		planned[resolution.Index] = request
	}
	if err = validatePlannedEffectDAG(planned); err != nil {
		return nil, err
	}
	return planned, nil
}

func validatePlannedEffectDAG(requests []harness.EffectRequest) error {
	indexes := make(map[harness.EffectID]int, len(requests))
	for index, request := range requests {
		if !request.Valid() || request.Schedule == nil || !request.Schedule.Valid() {
			return fmt.Errorf("%w: Effect at index %d has no frozen schedule", ErrEffectPlanInvalid, index)
		}
		indexes[request.ID] = index
	}
	state := make([]uint8, len(requests))
	var visit func(int) error
	visit = func(index int) error {
		switch state[index] {
		case 1:
			return fmt.Errorf("%w: dependency cycle at Effect %q", ErrEffectPlanInvalid, requests[index].ID)
		case 2:
			return nil
		}
		state[index] = 1
		for _, dependency := range requests[index].Schedule.Dependencies() {
			dependencyIndex, exists := indexes[dependency]
			if !exists {
				// Kernel may resolve this dependency to an Effect committed by an
				// earlier Decision in the same Run.
				continue
			}
			if err := visit(dependencyIndex); err != nil {
				return err
			}
		}
		if predecessor := requests[index].Schedule.ConflictPredecessor(); predecessor != "" {
			if dependencyIndex, exists := indexes[predecessor]; exists {
				if err := visit(dependencyIndex); err != nil {
					return err
				}
			}
		}
		state[index] = 2
		return nil
	}
	for index := range requests {
		if err := visit(index); err != nil {
			return err
		}
	}
	return nil
}
