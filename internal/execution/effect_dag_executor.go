package execution

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type effectConcurrencyLimitKey struct{}

func withEffectConcurrencyLimit(ctx context.Context, limit int) context.Context {
	return context.WithValue(ctx, effectConcurrencyLimitKey{}, limit)
}

func effectConcurrencyLimit(ctx context.Context, count int) int {
	if limit, ok := ctx.Value(effectConcurrencyLimitKey{}).(int); ok && limit > 0 && limit < count {
		return limit
	}
	return count
}

type effectExecutionGroup struct {
	key      string
	group    *effectDispatchGroup
	prepared []harness.PreparedEffect
}

func (dispatcher *EffectDispatcher) executeDAG(ctx context.Context, prepared []harness.PreparedEffect, resolutions []harnessports.EffectResolution, outcomes []harnessports.EffectExecutionOutcome, cacheHits map[int]harnessports.EffectResult) error {
	indexes := make(map[harness.EffectID]int, len(prepared))
	eligible := make([]bool, len(prepared))
	for _, resolution := range resolutions {
		index := resolution.Index
		outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: resolution.Request.ID, Descriptor: resolution.Descriptor, Err: resolution.Err}
		indexes[resolution.Request.ID] = index
		if resolution.Err != nil || !resolution.Descriptor.Accepts(prepared[index]) {
			if outcomes[index].Err == nil {
				outcomes[index].Err = ErrEffectBatchResultInvalid
			}
			continue
		}
		if err := validatePreparedEffectBoundary(prepared[index], resolution.Descriptor); err != nil {
			outcomes[index].Err = err
			continue
		}
		if result, hit := cacheHits[index]; hit {
			if err := validateEffectResultBoundary(result, resolution.Descriptor); err != nil {
				outcomes[index].Err = err
				continue
			}
			outcomes[index].Result = result.Clone()
			continue
		}
		eligible[index] = true
	}

	completed := make([]bool, len(prepared))
	diagnostics := make([]error, 0)
	remaining := 0
	for index := range prepared {
		if eligible[index] {
			remaining++
		} else {
			completed[index] = true
		}
	}
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready := make([]int, 0, remaining)
		progressed := false
		for index, effect := range prepared {
			if completed[index] {
				continue
			}
			blocked, failedDependency := false, harness.EffectID("")
			request := effect.Request()
			if request.Schedule != nil {
				for _, dependencyID := range request.Schedule.Dependencies() {
					dependencyIndex, inCollection := indexes[dependencyID]
					if !inCollection {
						continue
					}
					if !completed[dependencyIndex] {
						blocked = true
						break
					}
					if outcomes[dependencyIndex].Err != nil || !outcomes[dependencyIndex].Result.Valid() || outcomes[dependencyIndex].Result.Outcome() != harness.EffectOutcomeSucceeded {
						failedDependency = dependencyID
						break
					}
				}
				if predecessor := request.Schedule.ConflictPredecessor(); predecessor != "" && failedDependency == "" {
					if dependencyIndex, inCollection := indexes[predecessor]; inCollection {
						if !completed[dependencyIndex] {
							blocked = true
						} else if outcomes[dependencyIndex].Err != nil || !outcomes[dependencyIndex].Result.Valid() || outcomes[dependencyIndex].Result.Outcome() != harness.EffectOutcomeSucceeded {
							failedDependency = predecessor
						}
					}
				}
			}
			if blocked {
				continue
			}
			if failedDependency != "" {
				outcomes[index].Err = fmt.Errorf("%w: Effect %q dependency %q did not succeed", ErrEffectPlanInvalid, request.ID, failedDependency)
				completed[index] = true
				remaining--
				progressed = true
				continue
			}
			ready = append(ready, index)
		}
		ready = expandOrderedBatchReady(ready, completed, prepared, resolutions, indexes)
		if len(ready) == 0 {
			if progressed {
				continue
			}
			return fmt.Errorf("%w: no ready Effect in remaining DAG", ErrEffectPlanInvalid)
		}
		groups := compileReadyExecutionGroups(ready, prepared, resolutions)
		if err := dispatcher.executeReadyGroups(ctx, groups, outcomes); err != nil {
			var diagnostic *EffectBatchDiagnosticError
			if !errors.As(err, &diagnostic) {
				return err
			}
			diagnostics = append(diagnostics, err)
		}
		for _, index := range ready {
			completed[index] = true
			remaining--
		}
	}
	return errors.Join(diagnostics...)
}

// expandOrderedBatchReady coalesces only conflict-predecessor chains handled
// by one explicit Batch Handler. Data dependencies are never coalesced because
// their result must exist before the dependent Effect can run.
func expandOrderedBatchReady(ready []int, completed []bool, prepared []harness.PreparedEffect, resolutions []harnessports.EffectResolution, indexes map[harness.EffectID]int) []int {
	selected := make(map[int]struct{}, len(ready))
	for _, index := range ready {
		selected[index] = struct{}{}
	}
	for changed := true; changed; {
		changed = false
		for index, effect := range prepared {
			if completed[index] {
				continue
			}
			if _, exists := selected[index]; exists {
				continue
			}
			request := effect.Request()
			if request.Schedule == nil || request.Schedule.ConflictPredecessor() == "" || !resolutions[index].Descriptor.SupportsBatchExecute() {
				continue
			}
			predecessorIndex, exists := indexes[request.Schedule.ConflictPredecessor()]
			if !exists {
				continue
			}
			if _, predecessorSelected := selected[predecessorIndex]; !predecessorSelected {
				continue
			}
			predecessorRequest := prepared[predecessorIndex].Request()
			if predecessorRequest.HandlerKey != request.HandlerKey || predecessorRequest.HandlerVersion != request.HandlerVersion {
				continue
			}
			dataReady := true
			for _, dependencyID := range request.Schedule.Dependencies() {
				if dependencyIndex, inCollection := indexes[dependencyID]; inCollection && !completed[dependencyIndex] {
					dataReady = false
					break
				}
			}
			if !dataReady {
				continue
			}
			selected[index] = struct{}{}
			ready = append(ready, index)
			changed = true
		}
	}
	return ready
}

func compileReadyExecutionGroups(ready []int, prepared []harness.PreparedEffect, resolutions []harnessports.EffectResolution) []effectExecutionGroup {
	byKey := make(map[string]int, len(ready))
	groups := make([]effectExecutionGroup, 0, len(ready))
	for _, index := range ready {
		resolution := resolutions[index]
		key := resolution.Request.HandlerKey + "\x00" + resolution.Request.HandlerVersion
		position, exists := byKey[key]
		if !exists {
			position = len(groups)
			byKey[key] = position
			groups = append(groups, effectExecutionGroup{key: key, group: &effectDispatchGroup{handler: resolution.Handler, descriptor: resolution.Descriptor}})
		}
		group := &groups[position]
		group.group.indexes = append(group.group.indexes, index)
		group.group.requests = append(group.group.requests, resolution.Request.Clone())
		group.prepared = append(group.prepared, prepared[index].Clone())
	}
	return groups
}

func (dispatcher *EffectDispatcher) executeReadyGroups(ctx context.Context, groups []effectExecutionGroup, outcomes []harnessports.EffectExecutionOutcome) error {
	errorsByGroup := make([]error, len(groups))
	limit := effectConcurrencyLimit(ctx, len(groups))
	for start := 0; start < len(groups); start += limit {
		end := min(len(groups), start+limit)
		descriptors := make([]harnessports.EffectDescriptor, end-start)
		for index := start; index < end; index++ {
			descriptors[index-start] = groups[index].group.descriptor
		}
		permits := dispatcher.resources.acquireGroups(descriptors)
		var wait sync.WaitGroup
		wait.Add(end - start)
		for index := start; index < end; index++ {
			index := index
			permitIndex := index - start
			permit := permits[permitIndex]
			permits[permitIndex] = nil
			go func() {
				defer wait.Done()
				errorsByGroup[index] = dispatcher.executeReadyGroup(ctx, groups[index], permit, outcomes)
			}()
		}
		wait.Wait()
		releaseEffectResourcePermits(permits)
	}
	joined := make([]error, 0, len(errorsByGroup))
	for index, err := range errorsByGroup {
		if err != nil {
			joined = append(joined, fmt.Errorf("execute Effect DAG group %q: %w", groups[index].key, err))
		}
	}
	return errors.Join(joined...)
}

func (dispatcher *EffectDispatcher) executeReadyGroup(ctx context.Context, value effectExecutionGroup, permit *effectResourcePermit, outcomes []harnessports.EffectExecutionOutcome) error {
	group := value.group
	if permit == nil {
		pool := effectResourcePoolFor(group.descriptor)
		for _, index := range group.indexes {
			result, err, buildErr := newEffectResourceSaturationOutcome(outcomes[index].EffectID, pool)
			if buildErr != nil {
				return buildErr
			}
			outcomes[index].Result, outcomes[index].Err = result, err
		}
		return nil
	}
	if len(value.prepared) == 1 {
		result, executeErr := invokeEffectHandlerWithEvidence(ctx, group.descriptor, value.prepared, "execute", permit, func(callCtx context.Context) (harnessports.EffectResult, error) {
			return group.handler.Execute(callCtx, value.prepared[0])
		})
		index := group.indexes[0]
		if executeErr != nil {
			if result.Valid() {
				outcomes[index].Result = result
			}
			outcomes[index].Err = fmt.Errorf("execute Effect %q: %w", group.requests[0].ID, executeErr)
			return nil
		}
		if err := validateEffectResultBoundary(result, group.descriptor); err != nil {
			outcomes[index].Err = err
			return nil
		}
		outcomes[index].Result = result
		return nil
	}
	batch, ok := group.handler.(harnessports.EffectBatchExecutor)
	if !ok || !group.descriptor.SupportsBatchExecute() {
		permit.release()
		setExecutionGroupError(outcomes, group.indexes, ErrEffectBatchUnsupported)
		return nil
	}
	operation := "execute_batch"
	batchValues, batchErr := invokeEffectHandlerWithEvidence(ctx, group.descriptor, value.prepared, operation, permit, func(callCtx context.Context) ([]harnessports.EffectExecutionOutcome, error) {
		if group.descriptor.SupportsCommutativeWrite() {
			verifier, verified := group.handler.(harnessports.EffectCommutativityVerifier)
			if !verified {
				return nil, harnessports.ErrEffectCapabilityMismatch
			}
			if err := verifier.VerifyCommutativeBatch(callCtx, clonePreparedEffects(value.prepared)); err != nil {
				return nil, fmt.Errorf("verify commutative write batch: %w", err)
			}
		}
		return batch.ExecuteBatch(callCtx, clonePreparedEffects(value.prepared))
	})
	if batchErr != nil {
		if len(batchValues) == len(group.indexes) && mapExecutionBatch(outcomes, group, batchValues) {
			for _, index := range group.indexes {
				if outcomes[index].Err == nil {
					if err := validateEffectResultBoundary(outcomes[index].Result, group.descriptor); err != nil {
						outcomes[index].Result = harnessports.EffectResult{}
						outcomes[index].Err = err
					}
				}
			}
			return &EffectBatchDiagnosticError{cause: fmt.Errorf("execute Effect batch %s@%s returned item outcomes with method error: %w", group.descriptor.HandlerKey(), group.descriptor.Version(), batchErr)}
		}
		setExecutionGroupError(outcomes, group.indexes, fmt.Errorf("execute Effect batch %s@%s: %w", group.descriptor.HandlerKey(), group.descriptor.Version(), batchErr))
		return nil
	}
	if !mapExecutionBatch(outcomes, group, batchValues) {
		setExecutionGroupError(outcomes, group.indexes, ErrEffectBatchResultInvalid)
		return nil
	}
	for _, index := range group.indexes {
		if outcomes[index].Err == nil {
			if err := validateEffectResultBoundary(outcomes[index].Result, group.descriptor); err != nil {
				outcomes[index].Result = harnessports.EffectResult{}
				outcomes[index].Err = err
			}
		}
	}
	return nil
}
