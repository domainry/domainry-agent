package execution

import "github.com/domainry/domainry-agent/internal/harness"

// CommitFailureCorrelation is the payload-free diagnostic contract carried by
// a failed durable Harness commit to the background-loop owner. Identifier
// fields are irreversible content references; raw Run, Effect and owner values
// never cross this boundary.
type CommitFailureCorrelation struct {
	RunRef         string
	DecisionDigest harness.Digest
	EffectRef      string
	EffectBatchRef string
	ReleaseDigest  harness.Digest
	LeaseOwnerRef  string
	Signal         harness.SignalKind
	Fence          int64
	EffectCount    int
	BatchRef       string
	RunCount       int
	Retryable      bool
}

// CommitFailure is implemented by adapters that can safely enrich the one
// terminal worker log without forcing lower persistence layers to log and then
// return the same error.
type CommitFailure interface {
	error
	HarnessCommitFailureCorrelation() CommitFailureCorrelation
}
