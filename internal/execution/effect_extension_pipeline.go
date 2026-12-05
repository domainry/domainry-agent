package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var (
	ErrEffectExtensionInvalid       = errors.New("effect extension invalid")
	ErrEffectPolicyDenied           = errors.New("effect policy denied")
	ErrEffectObserverDiagnosticLost = errors.New("effect observer diagnostic could not be recorded")
)

type EffectExtensionPipeline struct {
	policies  []harnessports.EffectAdmissionPolicy
	observers []harnessports.EffectObserver
	sink      harnessports.EffectObserverDiagnosticSink
	digest    harness.Digest
}

func NewEffectExtensionPipeline(policies []harnessports.EffectAdmissionPolicy, observers []harnessports.EffectObserver, sink harnessports.EffectObserverDiagnosticSink) (*EffectExtensionPipeline, error) {
	pipeline := &EffectExtensionPipeline{policies: append([]harnessports.EffectAdmissionPolicy(nil), policies...), observers: append([]harnessports.EffectObserver(nil), observers...), sink: sink}
	if len(pipeline.observers) > 0 && sink == nil {
		return nil, ErrEffectExtensionInvalid
	}
	seen := make(map[string]bool, len(policies)+len(observers))
	descriptors := make([]harness.ExtensionDescriptor, 0, len(policies)+len(observers))
	for _, policy := range pipeline.policies {
		if policy == nil {
			return nil, ErrEffectExtensionInvalid
		}
		descriptor := policy.Descriptor()
		if !descriptor.Valid() || descriptor.Kind() != harness.ExtensionKindPolicy || seen[descriptor.Key()] {
			return nil, ErrEffectExtensionInvalid
		}
		seen[descriptor.Key()] = true
		descriptors = append(descriptors, descriptor)
	}
	for _, observer := range pipeline.observers {
		if observer == nil {
			return nil, ErrEffectExtensionInvalid
		}
		descriptor := observer.Descriptor()
		if !descriptor.Valid() || descriptor.Kind() != harness.ExtensionKindObserver || seen[descriptor.Key()] {
			return nil, ErrEffectExtensionInvalid
		}
		seen[descriptor.Key()] = true
		descriptors = append(descriptors, descriptor)
	}
	sort.Slice(pipeline.policies, func(i, j int) bool {
		return extensionLess(pipeline.policies[i].Descriptor(), pipeline.policies[j].Descriptor())
	})
	sort.Slice(pipeline.observers, func(i, j int) bool {
		return extensionLess(pipeline.observers[i].Descriptor(), pipeline.observers[j].Descriptor())
	})
	sort.Slice(descriptors, func(i, j int) bool { return extensionLess(descriptors[i], descriptors[j]) })
	raw, err := json.Marshal(descriptors)
	if err != nil {
		return nil, fmt.Errorf("compile Effect extension digest: %w", err)
	}
	pipeline.digest = harness.NewDigest(raw)
	return pipeline, nil
}

func extensionLess(left, right harness.ExtensionDescriptor) bool {
	if left.Order() != right.Order() {
		return left.Order() < right.Order()
	}
	return left.Key() < right.Key()
}

func EmptyEffectExtensionPipeline() (*EffectExtensionPipeline, error) {
	return NewEffectExtensionPipeline(nil, nil, nil)
}

func (pipeline *EffectExtensionPipeline) Digest() harness.Digest {
	if pipeline == nil {
		return ""
	}
	return pipeline.digest
}

func (pipeline *EffectExtensionPipeline) HasPolicies() bool {
	return pipeline != nil && len(pipeline.policies) > 0
}

func (pipeline *EffectExtensionPipeline) HasObservers() bool {
	return pipeline != nil && len(pipeline.observers) > 0
}

type EffectAdmissionReport struct {
	runtimeSpecDigest harness.Digest
	pipelineDigest    harness.Digest
	descriptors       []harness.Digest
	requestIDs        []harness.EffectID
	allowed           bool
	failure           *harness.EffectFailure
}

func (report EffectAdmissionReport) Failure() *harness.EffectFailure {
	if report.failure == nil {
		return nil
	}
	copy := *report.failure
	return &copy
}

func (report EffectAdmissionReport) Snapshot() (harness.InputSnapshot, error) {
	return harness.FreezeInputSnapshot("harness.effect-policy-decision", 1, struct {
		RuntimeSpec harness.Digest         `json:"runtime_spec_digest"`
		Pipeline    harness.Digest         `json:"pipeline_digest"`
		Descriptors []harness.Digest       `json:"descriptors"`
		EffectIDs   []harness.EffectID     `json:"effect_ids"`
		Allowed     bool                   `json:"allowed"`
		Failure     *harness.EffectFailure `json:"failure,omitempty"`
	}{report.runtimeSpecDigest, report.pipelineDigest, append([]harness.Digest(nil), report.descriptors...), append([]harness.EffectID(nil), report.requestIDs...), report.allowed, report.Failure()})
}

func (pipeline *EffectExtensionPipeline) Admit(ctx context.Context, requests []harness.EffectRequest) (EffectAdmissionReport, error) {
	report := EffectAdmissionReport{pipelineDigest: pipeline.Digest(), allowed: true, requestIDs: make([]harness.EffectID, len(requests))}
	if pipeline == nil || !pipeline.digest.Valid() || len(requests) == 0 {
		return report, ErrEffectExtensionInvalid
	}
	inputs := make([]harnessports.EffectAdmissionInput, len(requests))
	for index, request := range requests {
		if !request.Valid() {
			return report, ErrEffectExtensionInvalid
		}
		inputs[index] = harnessports.EffectAdmissionInput{Index: index, Request: request.Clone()}
		report.requestIDs[index] = request.ID
	}
	for _, policy := range pipeline.policies {
		descriptor := policy.Descriptor()
		report.descriptors = append(report.descriptors, descriptor.Digest())
		outcomes, callErr := invokeEffectPolicy(ctx, policy, inputs)
		if callErr != nil {
			failure, failureErr := harness.NewEffectFailure(harness.FailureClassInternal, "effect_policy_failed")
			if failureErr != nil {
				return report, errors.Join(callErr, failureErr)
			}
			report.allowed, report.failure = false, &failure
			return report, fmt.Errorf("apply Effect admission Policy %q: %w", descriptor.Key(), callErr)
		}
		if len(outcomes) != len(inputs) {
			failure, failureErr := harness.NewEffectFailure(harness.FailureClassInvalidContract, "effect_policy_result_invalid")
			if failureErr != nil {
				return report, errors.Join(ErrEffectExtensionInvalid, failureErr)
			}
			report.allowed, report.failure = false, &failure
			return report, ErrEffectExtensionInvalid
		}
		for index, outcome := range outcomes {
			if outcome.Index != index || outcome.EffectID != requests[index].ID || outcome.Err != nil || outcome.Allowed && outcome.Failure != nil || !outcome.Allowed && (outcome.Failure == nil || !outcome.Failure.Valid()) {
				failure, failureErr := harness.NewEffectFailure(harness.FailureClassInvalidContract, "effect_policy_result_invalid")
				if failureErr != nil {
					return report, errors.Join(ErrEffectExtensionInvalid, failureErr)
				}
				report.allowed, report.failure = false, &failure
				if outcome.Err != nil {
					return report, errors.Join(ErrEffectExtensionInvalid, outcome.Err)
				}
				return report, ErrEffectExtensionInvalid
			}
			if !outcome.Allowed {
				failure := *outcome.Failure
				report.allowed, report.failure = false, &failure
				return report, fmt.Errorf("%w: policy=%s effect=%s", ErrEffectPolicyDenied, descriptor.Key(), outcome.EffectID)
			}
		}
	}
	return report, nil
}

func invokeEffectPolicy(ctx context.Context, policy harnessports.EffectAdmissionPolicy, inputs []harnessports.EffectAdmissionInput) (outcomes []harnessports.EffectAdmissionOutcome, err error) {
	defer func() {
		if recover() != nil {
			outcomes, err = nil, errors.New("effect policy panicked")
		}
	}()
	return policy.AdmitEffects(ctx, append([]harnessports.EffectAdmissionInput(nil), inputs...))
}

func (pipeline *EffectExtensionPipeline) ObserveCommitted(ctx context.Context, settlements []harness.EffectSettlement) error {
	if pipeline == nil || !pipeline.digest.Valid() || len(settlements) == 0 {
		return nil
	}
	observations := make([]harnessports.EffectObservation, len(settlements))
	for index, settlement := range settlements {
		observation := harnessports.EffectObservation{Index: index, EffectID: settlement.EffectID, Outcome: settlement.Outcome}
		if settlement.Receipt != nil {
			observation.ResultDigest = settlement.Receipt.Result().Digest()
		}
		if settlement.Failure != nil {
			failure := *settlement.Failure
			observation.Failure = &failure
		}
		observations[index] = observation
	}
	for _, observer := range pipeline.observers {
		descriptor := observer.Descriptor()
		outcomes, callErr, panicked := invokeEffectObserver(ctx, observer, observations)
		diagnostics := make([]harnessports.EffectObserverDiagnostic, 0)
		ids := make([]harness.EffectID, 0)
		if panicked || callErr != nil || len(outcomes) != len(observations) {
			ids = append(ids, reportObservationIDs(observations)...)
			code := "observer_failed"
			if panicked {
				code = "observer_panicked"
			}
			diagnostics = append(diagnostics, newObserverDiagnostic(descriptor, code, ids))
		} else {
			for index, outcome := range outcomes {
				if outcome.Index != index || outcome.EffectID != observations[index].EffectID || outcome.Err != nil {
					ids = append(ids, observations[index].EffectID)
				}
			}
			if len(ids) > 0 {
				diagnostics = append(diagnostics, newObserverDiagnostic(descriptor, "observer_item_failed", ids))
			}
		}
		if len(diagnostics) == 0 {
			continue
		}
		if err := pipeline.sink.RecordEffectObserverDiagnostics(ctx, diagnostics); err != nil {
			return errors.Join(ErrEffectObserverDiagnosticLost, err, callErr)
		}
	}
	return nil
}

func invokeEffectObserver(ctx context.Context, observer harnessports.EffectObserver, observations []harnessports.EffectObservation) (outcomes []harnessports.EffectObservationOutcome, err error, panicked bool) {
	defer func() {
		if recover() != nil {
			outcomes, err, panicked = nil, errors.New("effect observer panicked"), true
		}
	}()
	owned := make([]harnessports.EffectObservation, len(observations))
	copy(owned, observations)
	for index := range owned {
		if owned[index].Failure != nil {
			failure := *owned[index].Failure
			owned[index].Failure = &failure
		}
	}
	outcomes, err = observer.ObserveEffects(ctx, owned)
	return outcomes, err, false
}

func reportObservationIDs(values []harnessports.EffectObservation) []harness.EffectID {
	ids := make([]harness.EffectID, len(values))
	for index, value := range values {
		ids[index] = value.EffectID
	}
	return ids
}

func newObserverDiagnostic(descriptor harness.ExtensionDescriptor, code string, ids []harness.EffectID) harnessports.EffectObserverDiagnostic {
	return harnessports.EffectObserverDiagnostic{
		ObserverKey: descriptor.Key(), DescriptorDigest: descriptor.Digest(),
		Critical: descriptor.Criticality() == harness.ExtensionCriticalityCritical, Code: code,
		EffectIDs: append([]harness.EffectID(nil), ids...),
	}
}

type MemoryEffectObserverDiagnosticSink struct {
	mu       sync.Mutex
	capacity int
	items    []harnessports.EffectObserverDiagnostic
}

func NewMemoryEffectObserverDiagnosticSink(capacity int) (*MemoryEffectObserverDiagnosticSink, error) {
	if capacity < 1 || capacity > 4096 {
		return nil, ErrEffectExtensionInvalid
	}
	return &MemoryEffectObserverDiagnosticSink{capacity: capacity}, nil
}

func (sink *MemoryEffectObserverDiagnosticSink) RecordEffectObserverDiagnostics(_ context.Context, diagnostics []harnessports.EffectObserverDiagnostic) error {
	if sink == nil || len(diagnostics) == 0 || len(diagnostics) > 256 {
		return ErrEffectExtensionInvalid
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, diagnostic := range diagnostics {
		copy := diagnostic
		copy.EffectIDs = append([]harness.EffectID(nil), diagnostic.EffectIDs...)
		sink.items = append(sink.items, copy)
	}
	if len(sink.items) > sink.capacity {
		sink.items = append([]harnessports.EffectObserverDiagnostic(nil), sink.items[len(sink.items)-sink.capacity:]...)
	}
	return nil
}

func (sink *MemoryEffectObserverDiagnosticSink) Snapshot() []harnessports.EffectObserverDiagnostic {
	if sink == nil {
		return nil
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	values := make([]harnessports.EffectObserverDiagnostic, len(sink.items))
	copy(values, sink.items)
	for index := range values {
		values[index].EffectIDs = append([]harness.EffectID(nil), values[index].EffectIDs...)
	}
	return values
}
