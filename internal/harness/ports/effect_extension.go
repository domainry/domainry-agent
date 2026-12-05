package ports

import (
	"context"

	"github.com/domainry/domainry-agent/internal/harness"
)

type EffectAdmissionInput struct {
	Index   int
	Request harness.EffectRequest
}

type EffectAdmissionOutcome struct {
	Index    int
	EffectID harness.EffectID
	Allowed  bool
	Failure  *harness.EffectFailure
	Err      error
}

// EffectAdmissionPolicy may only allow or deny the exact immutable requests.
// It cannot return a replacement request, authorization, plan or result.
type EffectAdmissionPolicy interface {
	Descriptor() harness.ExtensionDescriptor
	AdmitEffects(context.Context, []EffectAdmissionInput) ([]EffectAdmissionOutcome, error)
}

type EffectObservation struct {
	Index        int
	EffectID     harness.EffectID
	Outcome      harness.EffectOutcome
	ResultDigest harness.Digest
	Failure      *harness.EffectFailure
}

type EffectObservationOutcome struct {
	Index    int
	EffectID harness.EffectID
	Err      error
}

// EffectObserver receives only committed settlement facts. Its return type has
// no decision or mutation field, so it cannot alter Kernel state or receipts.
type EffectObserver interface {
	Descriptor() harness.ExtensionDescriptor
	ObserveEffects(context.Context, []EffectObservation) ([]EffectObservationOutcome, error)
}

type EffectObserverDiagnostic struct {
	ObserverKey      string
	DescriptorDigest harness.Digest
	Critical         bool
	Code             string
	EffectIDs        []harness.EffectID
}

type EffectObserverDiagnosticSink interface {
	RecordEffectObserverDiagnostics(context.Context, []EffectObserverDiagnostic) error
}
