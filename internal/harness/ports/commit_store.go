package ports

import (
	"context"
	"errors"

	"github.com/domainry/domainry-agent/internal/harness"
)

var (
	ErrPreparedEffectLoadInvalid = errors.New("prepared Effect load invalid")
)

// CommitDecisionStore is the single durable boundary for a Kernel decision and
// all participants that must become visible atomically with it.
type CommitDecisionStore interface {
	CommitDecision(context.Context, harness.CommitRequest) (harness.CommitReceipt, error)
	LoadCommittedState(context.Context, string, string, harness.RunID) (harness.CommittedState, bool, error)
}

// CommitDecisionBatchStore commits independent Run decisions in one database
// transaction using set-based state, Journal and Projection writes. It must not
// implement this plural port by looping CommitDecision.
type CommitDecisionBatchStore interface {
	CommitDecisionBatch(context.Context, []harness.CommitRequest) ([]harness.CommitReceipt, error)
}

// PreparedEffectRecord keeps every recovered plan associated with its input
// index and stable EffectID. Implementations must load the collection with a
// set query; a plural method that loops single-row reads violates this port.
type PreparedEffectRecord struct {
	Index    int
	EffectID harness.EffectID
	Prepared harness.PreparedEffect
}

// PreparedEffectStore is the durable recovery side of CommitDecisionStore.
// Prepared plans are immutable and were committed before any external call.
type PreparedEffectStore interface {
	LoadPreparedEffects(context.Context, string, string, harness.RunID, []harness.EffectID) ([]PreparedEffectRecord, error)
}
