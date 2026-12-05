package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var (
	ErrEffectDispatcherInvalid  = errors.New("effect dispatcher invalid")
	ErrEffectBatchUnsupported   = errors.New("effect handler does not support true batch execution")
	ErrEffectBatchResultInvalid = errors.New("effect batch result invalid")
)

// EffectBatchDiagnosticError reports a method-level batch failure after the
// Handler also returned an identity-complete item collection. Runtime must
// settle those per-item receipts before returning this diagnostic upstream.
type EffectBatchDiagnosticError struct{ cause error }

func (err *EffectBatchDiagnosticError) Error() string {
	if err == nil || err.cause == nil {
		return ""
	}
	return err.cause.Error()
}
func (err *EffectBatchDiagnosticError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

// EffectDispatcher resolves immutable Handler registrations and preserves
// collection semantics. A multi-item group never falls back to a loop over the
// Handler's single-item external method.
type EffectDispatcher struct {
	registry  *harnessports.EffectRegistry
	resources *effectResourceController
	cache     EffectResultCache
}

func NewEffectDispatcher(registry *harnessports.EffectRegistry) (*EffectDispatcher, error) {
	return NewEffectDispatcherWithResourceLimits(registry, DefaultEffectResourceLimits())
}

func NewEffectDispatcherWithResourceLimits(registry *harnessports.EffectRegistry, limits EffectResourceLimits) (*EffectDispatcher, error) {
	cache, err := NewMemoryEffectResultCache(2048)
	if err != nil {
		return nil, err
	}
	return NewEffectDispatcherWithCache(registry, limits, cache)
}

func NewEffectDispatcherWithCache(registry *harnessports.EffectRegistry, limits EffectResourceLimits, cache EffectResultCache) (*EffectDispatcher, error) {
	if registry == nil || cache == nil {
		return nil, ErrEffectDispatcherInvalid
	}
	if _, err := registry.Snapshot(); err != nil {
		return nil, fmt.Errorf("compile Effect Dispatcher Registry: %w", err)
	}
	resources, err := newEffectResourceController(limits)
	if err != nil {
		return nil, err
	}
	return &EffectDispatcher{registry: registry, resources: resources, cache: cache}, nil
}

type effectDispatchGroup struct {
	handler    harnessports.EffectHandler
	descriptor harnessports.EffectDescriptor
	indexes    []int
	requests   []harness.EffectRequest
}

func (dispatcher *EffectDispatcher) PrepareBatch(ctx context.Context, requests []harness.EffectRequest) ([]harnessports.EffectPreparationOutcome, error) {
	if dispatcher == nil || dispatcher.registry == nil || dispatcher.resources == nil || len(requests) == 0 {
		return nil, ErrEffectDispatcherInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	planned, err := dispatcher.CompileBatch(requests)
	if err != nil {
		return nil, err
	}
	requests = planned
	resolutions, err := dispatcher.registry.ResolveBatch(requests)
	if err != nil {
		return nil, fmt.Errorf("resolve Effect batch: %w", err)
	}
	outcomes := make([]harnessports.EffectPreparationOutcome, len(requests))
	groups := make(map[string]*effectDispatchGroup, len(resolutions))
	order := make([]string, 0, len(resolutions))
	for _, resolution := range resolutions {
		outcomes[resolution.Index] = harnessports.EffectPreparationOutcome{Index: resolution.Index, EffectID: resolution.Request.ID, Err: resolution.Err}
		if resolution.Err != nil {
			continue
		}
		if boundaryErr := validateEffectRequestBoundary(resolution.Request, resolution.Descriptor); boundaryErr != nil {
			outcomes[resolution.Index].Err = boundaryErr
			continue
		}
		key := resolution.Request.HandlerKey + "\x00" + resolution.Request.HandlerVersion
		group := groups[key]
		if group == nil {
			group = &effectDispatchGroup{handler: resolution.Handler, descriptor: resolution.Descriptor}
			groups[key] = group
			order = append(order, key)
		}
		group.indexes = append(group.indexes, resolution.Index)
		group.requests = append(group.requests, resolution.Request.Clone())
	}
	descriptors := make([]harnessports.EffectDescriptor, len(order))
	for index, key := range order {
		descriptors[index] = groups[key].descriptor
	}
	permits := dispatcher.resources.acquireGroups(descriptors)
	defer releaseEffectResourcePermits(permits)
	for groupIndex, key := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := groups[key]
		permit := permits[groupIndex]
		if permit == nil {
			setPreparationGroupError(outcomes, group.indexes, fmt.Errorf("%w: %s", ErrEffectResourceSaturated, effectResourcePoolFor(group.descriptor)))
			continue
		}
		permits[groupIndex] = nil
		if len(group.requests) == 1 {
			prepared, prepareErr := invokeEffectHandlerWithEvidence(ctx, group.descriptor, nil, "prepare", permit, func(callCtx context.Context) (harness.PreparedEffect, error) {
				return group.handler.Prepare(callCtx, group.requests[0])
			})
			index := group.indexes[0]
			if prepareErr != nil {
				outcomes[index].Err = fmt.Errorf("prepare Effect %q: %w", group.requests[0].ID, prepareErr)
				continue
			}
			if !group.descriptor.Accepts(prepared) || !prepared.Matches(group.requests[0]) {
				outcomes[index].Err = ErrEffectBatchResultInvalid
				continue
			}
			if boundaryErr := validatePreparedEffectBoundary(prepared, group.descriptor); boundaryErr != nil {
				outcomes[index].Err = boundaryErr
				continue
			}
			outcomes[index].Prepared = prepared.Clone()
			continue
		}
		batch, ok := group.handler.(harnessports.EffectBatchPreparer)
		if !ok || !group.descriptor.SupportsBatchPrepare() {
			permit.release()
			setPreparationGroupError(outcomes, group.indexes, ErrEffectBatchUnsupported)
			continue
		}
		values, batchErr := invokeEffectHandlerWithEvidence(ctx, group.descriptor, nil, "prepare_batch", permit, func(callCtx context.Context) ([]harnessports.EffectPreparationOutcome, error) {
			return batch.PrepareBatch(callCtx, cloneEffectRequests(group.requests))
		})
		if batchErr != nil {
			setPreparationGroupError(outcomes, group.indexes, fmt.Errorf("prepare Effect batch %s@%s: %w", group.descriptor.HandlerKey(), group.descriptor.Version(), batchErr))
			continue
		}
		if !mapPreparationBatch(outcomes, group, values) {
			setPreparationGroupError(outcomes, group.indexes, ErrEffectBatchResultInvalid)
			continue
		}
		for _, index := range group.indexes {
			if outcomes[index].Err == nil {
				if boundaryErr := validatePreparedEffectBoundary(outcomes[index].Prepared, group.descriptor); boundaryErr != nil {
					outcomes[index].Prepared = harness.PreparedEffect{}
					outcomes[index].Err = boundaryErr
				}
			}
		}
	}
	return outcomes, nil
}

func (dispatcher *EffectDispatcher) ExecuteBatch(ctx context.Context, prepared []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	if dispatcher == nil || dispatcher.registry == nil || dispatcher.resources == nil || len(prepared) == 0 {
		return nil, ErrEffectDispatcherInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	requests := make([]harness.EffectRequest, len(prepared))
	for index, effect := range prepared {
		if !effect.Valid() {
			return nil, ErrEffectDispatcherInvalid
		}
		requests[index] = effect.Request()
	}
	resolutions, err := dispatcher.registry.ResolveBatch(requests)
	if err != nil {
		return nil, fmt.Errorf("resolve prepared Effect batch: %w", err)
	}
	outcomes := make([]harnessports.EffectExecutionOutcome, len(prepared))
	hits, cacheKeys, err := dispatcher.loadEffectCache(ctx, prepared, resolutions)
	if err != nil {
		return nil, err
	}
	if err = dispatcher.executeDAG(ctx, prepared, resolutions, outcomes, hits); err != nil {
		var diagnostic *EffectBatchDiagnosticError
		if !errors.As(err, &diagnostic) {
			return nil, err
		}
		return outcomes, err
	}
	if err = dispatcher.storeEffectCache(ctx, outcomes, hits, cacheKeys); err != nil {
		return outcomes, err
	}
	return outcomes, nil
}

type effectObservationKind uint8

const (
	effectObservationInspect effectObservationKind = iota + 1
	effectObservationReconcile
)

type effectObservationPlan struct {
	kind           effectObservationKind
	count          int
	groups         map[string]*effectDispatchGroup
	preparedGroups map[string][]harness.PreparedEffect
	order          []string
}

// InspectBatch and ReconcileBatch never degrade a recovered collection into N
// single external calls. Capability preflight completes for every Handler
// group before the first observation, so an unsupported group cannot leave a
// partially observed collection.
func (dispatcher *EffectDispatcher) InspectBatch(ctx context.Context, prepared []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	return dispatcher.observeBatch(ctx, prepared, effectObservationInspect)
}

func (dispatcher *EffectDispatcher) ReconcileBatch(ctx context.Context, prepared []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	return dispatcher.observeBatch(ctx, prepared, effectObservationReconcile)
}

// RecoverBatch prefers side-effect-free Inspect and falls back to Reconcile
// only for descriptors that do not provide Inspect. The split is by immutable
// Handler capability, never by item loops over single external methods.
func (dispatcher *EffectDispatcher) RecoverBatch(ctx context.Context, prepared []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	if dispatcher == nil || dispatcher.registry == nil || dispatcher.resources == nil || len(prepared) == 0 {
		return nil, ErrEffectDispatcherInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	requests := make([]harness.EffectRequest, len(prepared))
	for index, effect := range prepared {
		if !effect.Valid() {
			return nil, ErrEffectDispatcherInvalid
		}
		requests[index] = effect.Request()
	}
	resolutions, err := dispatcher.registry.ResolveBatch(requests)
	if err != nil {
		return nil, fmt.Errorf("resolve prepared Effect recovery batch: %w", err)
	}
	inspectValues := make([]harness.PreparedEffect, 0, len(prepared))
	inspectIndexes := make([]int, 0, len(prepared))
	reconcileValues := make([]harness.PreparedEffect, 0, len(prepared))
	reconcileIndexes := make([]int, 0, len(prepared))
	for _, resolution := range resolutions {
		if resolution.Err != nil || !resolution.Descriptor.Accepts(prepared[resolution.Index]) {
			return nil, fmt.Errorf("recover Effect %q: %w", resolution.Request.ID, ErrEffectBatchResultInvalid)
		}
		switch {
		case resolution.Descriptor.SupportsInspect():
			inspectValues = append(inspectValues, prepared[resolution.Index].Clone())
			inspectIndexes = append(inspectIndexes, resolution.Index)
		case resolution.Descriptor.SupportsReconcile():
			reconcileValues = append(reconcileValues, prepared[resolution.Index].Clone())
			reconcileIndexes = append(reconcileIndexes, resolution.Index)
		default:
			return nil, fmt.Errorf("recover Effect %q: %w", resolution.Request.ID, ErrEffectBatchUnsupported)
		}
	}
	inspectPlan, err := dispatcher.compileObservationPlan(inspectValues, effectObservationInspect)
	if err != nil {
		return nil, err
	}
	reconcilePlan, err := dispatcher.compileObservationPlan(reconcileValues, effectObservationReconcile)
	if err != nil {
		return nil, err
	}
	outcomes := make([]harnessports.EffectExecutionOutcome, len(prepared))
	if err = dispatcher.executeObservationPlan(ctx, inspectPlan, outcomes, inspectIndexes); err != nil {
		return nil, err
	}
	if err = dispatcher.executeObservationPlan(ctx, reconcilePlan, outcomes, reconcileIndexes); err != nil {
		return nil, err
	}
	return outcomes, nil
}

// CompensateBatch executes explicit compensation Effects. The original
// successful receipt is supplied as immutable evidence; compensation has its
// own EffectID/idempotency key and returns its own settlement receipt.
func (dispatcher *EffectDispatcher) CompensateBatch(ctx context.Context, compensations []harnessports.EffectCompensation) ([]harnessports.EffectExecutionOutcome, error) {
	if dispatcher == nil || dispatcher.registry == nil || dispatcher.resources == nil || len(compensations) == 0 {
		return nil, ErrEffectDispatcherInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	requests := make([]harness.EffectRequest, len(compensations))
	for index, compensation := range compensations {
		if !compensation.Valid() {
			return nil, ErrEffectDispatcherInvalid
		}
		requests[index] = compensation.Prepared().Request()
	}
	resolutions, err := dispatcher.registry.ResolveBatch(requests)
	if err != nil {
		return nil, fmt.Errorf("resolve compensation Effect batch: %w", err)
	}
	groups := make(map[string]*effectDispatchGroup, len(resolutions))
	compensationGroups := make(map[string][]harnessports.EffectCompensation, len(resolutions))
	order := make([]string, 0, len(resolutions))
	for _, resolution := range resolutions {
		prepared := compensations[resolution.Index].Prepared()
		if resolution.Err != nil || !resolution.Descriptor.Accepts(prepared) || !resolution.Descriptor.SupportsCompensate() || validatePreparedEffectBoundary(prepared, resolution.Descriptor) != nil {
			return nil, fmt.Errorf("compensate Effect %q: %w", resolution.Request.ID, ErrEffectBatchUnsupported)
		}
		key := resolution.Request.HandlerKey + "\x00" + resolution.Request.HandlerVersion
		group := groups[key]
		if group == nil {
			group = &effectDispatchGroup{handler: resolution.Handler, descriptor: resolution.Descriptor}
			groups[key] = group
			order = append(order, key)
		}
		group.indexes = append(group.indexes, resolution.Index)
		group.requests = append(group.requests, resolution.Request.Clone())
		compensationGroups[key] = append(compensationGroups[key], compensations[resolution.Index])
	}
	for _, key := range order {
		group := groups[key]
		if len(group.requests) == 1 {
			if _, ok := group.handler.(harnessports.EffectCompensator); !ok {
				return nil, ErrEffectBatchUnsupported
			}
			continue
		}
		if _, ok := group.handler.(harnessports.EffectBatchCompensator); !ok || !group.descriptor.SupportsBatchCompensate() {
			return nil, ErrEffectBatchUnsupported
		}
	}
	outcomes := make([]harnessports.EffectExecutionOutcome, len(compensations))
	descriptors := make([]harnessports.EffectDescriptor, len(order))
	for index, key := range order {
		descriptors[index] = groups[key].descriptor
	}
	permits := dispatcher.resources.acquireGroups(descriptors)
	defer releaseEffectResourcePermits(permits)
	for groupIndex, key := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := groups[key]
		permit := permits[groupIndex]
		if permit == nil {
			pool := effectResourcePoolFor(group.descriptor)
			for _, index := range group.indexes {
				resourceResult, resourceErr, buildErr := newEffectResourceSaturationOutcome(requests[index].ID, pool)
				if buildErr != nil {
					return nil, buildErr
				}
				outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: requests[index].ID, Descriptor: group.descriptor, Result: resourceResult, Err: resourceErr}
			}
			continue
		}
		permits[groupIndex] = nil
		values := compensationGroups[key]
		preparedValues := make([]harness.PreparedEffect, len(values))
		for index, value := range values {
			preparedValues[index] = value.Prepared()
		}
		if len(values) == 1 {
			value := values[0]
			result, compensateErr := invokeEffectHandlerWithEvidence(ctx, group.descriptor, preparedValues, "compensate", permit, func(callCtx context.Context) (harnessports.EffectResult, error) {
				return group.handler.(harnessports.EffectCompensator).Compensate(callCtx, value.Prepared(), value.Original())
			})
			index := group.indexes[0]
			outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: group.requests[0].ID, Descriptor: group.descriptor, Result: result, Err: compensateErr}
			if compensateErr == nil && validateEffectResultBoundary(result, group.descriptor) != nil {
				outcomes[index].Result = harnessports.EffectResult{}
				outcomes[index].Err = ErrEffectBatchResultInvalid
			}
			continue
		}
		batchValues, batchErr := invokeEffectHandlerWithEvidence(ctx, group.descriptor, preparedValues, "compensate_batch", permit, func(callCtx context.Context) ([]harnessports.EffectExecutionOutcome, error) {
			return group.handler.(harnessports.EffectBatchCompensator).CompensateBatch(callCtx, cloneEffectCompensations(values))
		})
		if batchErr != nil {
			return nil, fmt.Errorf("compensate Effect batch %s@%s: %w", group.descriptor.HandlerKey(), group.descriptor.Version(), batchErr)
		}
		if !mapExecutionBatch(outcomes, group, batchValues) {
			return nil, ErrEffectBatchResultInvalid
		}
		for _, index := range group.indexes {
			if outcomes[index].Err == nil && validateEffectResultBoundary(outcomes[index].Result, group.descriptor) != nil {
				outcomes[index].Result = harnessports.EffectResult{}
				outcomes[index].Err = ErrEffectBatchResultInvalid
			}
		}
	}
	return outcomes, nil
}

func (dispatcher *EffectDispatcher) observeBatch(ctx context.Context, prepared []harness.PreparedEffect, kind effectObservationKind) ([]harnessports.EffectExecutionOutcome, error) {
	if dispatcher == nil || dispatcher.registry == nil || len(prepared) == 0 {
		return nil, ErrEffectDispatcherInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	plan, err := dispatcher.compileObservationPlan(prepared, kind)
	if err != nil {
		return nil, err
	}
	outcomes := make([]harnessports.EffectExecutionOutcome, len(prepared))
	indexes := make([]int, len(prepared))
	for index := range indexes {
		indexes[index] = index
	}
	if err = dispatcher.executeObservationPlan(ctx, plan, outcomes, indexes); err != nil {
		return nil, err
	}
	return outcomes, nil
}

func (dispatcher *EffectDispatcher) compileObservationPlan(prepared []harness.PreparedEffect, kind effectObservationKind) (effectObservationPlan, error) {
	plan := effectObservationPlan{kind: kind, count: len(prepared)}
	if len(prepared) == 0 {
		return plan, nil
	}
	if kind != effectObservationInspect && kind != effectObservationReconcile {
		return effectObservationPlan{}, ErrEffectDispatcherInvalid
	}
	requests := make([]harness.EffectRequest, len(prepared))
	for index, effect := range prepared {
		if !effect.Valid() {
			return effectObservationPlan{}, ErrEffectDispatcherInvalid
		}
		requests[index] = effect.Request()
	}
	resolutions, err := dispatcher.registry.ResolveBatch(requests)
	if err != nil {
		return effectObservationPlan{}, fmt.Errorf("resolve prepared Effect observation batch: %w", err)
	}
	plan.groups = make(map[string]*effectDispatchGroup, len(resolutions))
	plan.preparedGroups = make(map[string][]harness.PreparedEffect, len(resolutions))
	plan.order = make([]string, 0, len(resolutions))
	for _, resolution := range resolutions {
		supported := kind == effectObservationInspect && resolution.Descriptor.SupportsInspect() || kind == effectObservationReconcile && resolution.Descriptor.SupportsReconcile()
		if resolution.Err != nil || !resolution.Descriptor.Accepts(prepared[resolution.Index]) || !supported || validatePreparedEffectBoundary(prepared[resolution.Index], resolution.Descriptor) != nil {
			return effectObservationPlan{}, fmt.Errorf("observe Effect %q: %w", resolution.Request.ID, ErrEffectBatchUnsupported)
		}
		key := resolution.Request.HandlerKey + "\x00" + resolution.Request.HandlerVersion
		group := plan.groups[key]
		if group == nil {
			group = &effectDispatchGroup{handler: resolution.Handler, descriptor: resolution.Descriptor}
			plan.groups[key] = group
			plan.order = append(plan.order, key)
		}
		group.indexes = append(group.indexes, resolution.Index)
		group.requests = append(group.requests, resolution.Request.Clone())
		plan.preparedGroups[key] = append(plan.preparedGroups[key], prepared[resolution.Index].Clone())
	}
	for _, key := range plan.order {
		group := plan.groups[key]
		if len(group.requests) == 1 {
			if kind == effectObservationInspect {
				if _, ok := group.handler.(harnessports.EffectInspector); !ok {
					return effectObservationPlan{}, ErrEffectBatchUnsupported
				}
			} else if _, ok := group.handler.(harnessports.EffectReconciler); !ok {
				return effectObservationPlan{}, ErrEffectBatchUnsupported
			}
			continue
		}
		if kind == effectObservationInspect {
			if _, ok := group.handler.(harnessports.EffectBatchInspector); !ok || !group.descriptor.SupportsBatchInspect() {
				return effectObservationPlan{}, ErrEffectBatchUnsupported
			}
		} else if _, ok := group.handler.(harnessports.EffectBatchReconciler); !ok || !group.descriptor.SupportsBatchReconcile() {
			return effectObservationPlan{}, ErrEffectBatchUnsupported
		}
	}
	return plan, nil
}

func (dispatcher *EffectDispatcher) executeObservationPlan(ctx context.Context, plan effectObservationPlan, target []harnessports.EffectExecutionOutcome, targetIndexes []int) error {
	if plan.count == 0 {
		return nil
	}
	if len(targetIndexes) != plan.count {
		return ErrEffectDispatcherInvalid
	}
	local := make([]harnessports.EffectExecutionOutcome, plan.count)
	descriptors := make([]harnessports.EffectDescriptor, len(plan.order))
	for index, key := range plan.order {
		descriptors[index] = plan.groups[key].descriptor
	}
	permits := dispatcher.resources.acquireGroups(descriptors)
	defer releaseEffectResourcePermits(permits)
	for groupIndex, key := range plan.order {
		if err := ctx.Err(); err != nil {
			return err
		}
		group := plan.groups[key]
		permit := permits[groupIndex]
		if permit == nil {
			return fmt.Errorf("observe Effect resource: %w: %s", ErrEffectResourceSaturated, effectResourcePoolFor(group.descriptor))
		}
		permits[groupIndex] = nil
		values := plan.preparedGroups[key]
		if len(values) == 1 {
			var result harnessports.EffectResult
			var observeErr error
			if plan.kind == effectObservationInspect {
				result, observeErr = invokeEffectHandlerWithEvidence(ctx, group.descriptor, values, "inspect", permit, func(callCtx context.Context) (harnessports.EffectResult, error) {
					return group.handler.(harnessports.EffectInspector).Inspect(callCtx, values[0])
				})
			} else {
				result, observeErr = invokeEffectHandlerWithEvidence(ctx, group.descriptor, values, "reconcile", permit, func(callCtx context.Context) (harnessports.EffectResult, error) {
					return group.handler.(harnessports.EffectReconciler).Reconcile(callCtx, values[0])
				})
			}
			index := group.indexes[0]
			local[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: group.requests[0].ID, Descriptor: group.descriptor, Result: result, Err: observeErr}
			if observeErr == nil && validateEffectResultBoundary(result, group.descriptor) != nil {
				local[index].Result = harnessports.EffectResult{}
				local[index].Err = ErrEffectBatchResultInvalid
			}
			continue
		}
		var batchValues []harnessports.EffectExecutionOutcome
		var batchErr error
		if plan.kind == effectObservationInspect {
			batchValues, batchErr = invokeEffectHandlerWithEvidence(ctx, group.descriptor, values, "inspect_batch", permit, func(callCtx context.Context) ([]harnessports.EffectExecutionOutcome, error) {
				return group.handler.(harnessports.EffectBatchInspector).InspectBatch(callCtx, clonePreparedEffects(values))
			})
		} else {
			batchValues, batchErr = invokeEffectHandlerWithEvidence(ctx, group.descriptor, values, "reconcile_batch", permit, func(callCtx context.Context) ([]harnessports.EffectExecutionOutcome, error) {
				return group.handler.(harnessports.EffectBatchReconciler).ReconcileBatch(callCtx, clonePreparedEffects(values))
			})
		}
		if batchErr != nil {
			return fmt.Errorf("observe Effect batch %s@%s: %w", group.descriptor.HandlerKey(), group.descriptor.Version(), batchErr)
		}
		if !mapExecutionBatch(local, group, batchValues) {
			return ErrEffectBatchResultInvalid
		}
		for _, index := range group.indexes {
			if local[index].Err == nil && validateEffectResultBoundary(local[index].Result, group.descriptor) != nil {
				local[index].Result = harnessports.EffectResult{}
				local[index].Err = ErrEffectBatchResultInvalid
			}
		}
	}
	for localIndex, outcome := range local {
		globalIndex := targetIndexes[localIndex]
		outcome.Index = globalIndex
		target[globalIndex] = outcome
	}
	return nil
}

func mapPreparationBatch(outcomes []harnessports.EffectPreparationOutcome, group *effectDispatchGroup, values []harnessports.EffectPreparationOutcome) bool {
	if len(values) != len(group.indexes) {
		return false
	}
	seen := make(map[int]bool, len(values))
	for _, value := range values {
		if value.Index < 0 || value.Index >= len(group.indexes) || seen[value.Index] {
			return false
		}
		seen[value.Index] = true
		globalIndex := group.indexes[value.Index]
		expected := group.requests[value.Index]
		if value.EffectID != expected.ID || value.Err == nil && (!group.descriptor.Accepts(value.Prepared) || !value.Prepared.Matches(expected)) {
			return false
		}
		outcomes[globalIndex] = harnessports.EffectPreparationOutcome{Index: globalIndex, EffectID: expected.ID, Prepared: value.Prepared.Clone(), Err: value.Err}
	}
	return len(seen) == len(group.indexes)
}

func mapExecutionBatch(outcomes []harnessports.EffectExecutionOutcome, group *effectDispatchGroup, values []harnessports.EffectExecutionOutcome) bool {
	if len(values) != len(group.indexes) {
		return false
	}
	seen := make(map[int]bool, len(values))
	for _, value := range values {
		if value.Index < 0 || value.Index >= len(group.indexes) || seen[value.Index] {
			return false
		}
		seen[value.Index] = true
		globalIndex := group.indexes[value.Index]
		expected := group.requests[value.Index]
		if value.EffectID != expected.ID || value.Err == nil && !value.Result.Valid() {
			return false
		}
		outcomes[globalIndex] = harnessports.EffectExecutionOutcome{Index: globalIndex, EffectID: expected.ID, Descriptor: group.descriptor, Result: value.Result, Err: value.Err}
	}
	return len(seen) == len(group.indexes)
}

func setPreparationGroupError(outcomes []harnessports.EffectPreparationOutcome, indexes []int, err error) {
	for _, index := range indexes {
		outcomes[index].Prepared = harness.PreparedEffect{}
		outcomes[index].Err = err
	}
}

func setExecutionGroupError(outcomes []harnessports.EffectExecutionOutcome, indexes []int, err error) {
	for _, index := range indexes {
		outcomes[index].Result = harnessports.EffectResult{}
		outcomes[index].Err = err
	}
}

func cloneEffectRequests(values []harness.EffectRequest) []harness.EffectRequest {
	cloned := make([]harness.EffectRequest, len(values))
	for index, value := range values {
		cloned[index] = value.Clone()
	}
	return cloned
}

func clonePreparedEffects(values []harness.PreparedEffect) []harness.PreparedEffect {
	cloned := make([]harness.PreparedEffect, len(values))
	for index, value := range values {
		cloned[index] = value.Clone()
	}
	return cloned
}

func cloneEffectCompensations(values []harnessports.EffectCompensation) []harnessports.EffectCompensation {
	cloned := make([]harnessports.EffectCompensation, len(values))
	for index, value := range values {
		cloned[index] = value.Clone()
	}
	return cloned
}
