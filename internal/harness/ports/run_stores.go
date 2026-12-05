package ports

import (
	"context"
	"errors"
	"reflect"

	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrRunStoresInvalid = errors.New("Harness Run stores invalid")

const runStoreCapabilityManifest = "commit-decision:v1\ncommitted-state:v1\nprepared-effect-batch:v1"

// RunStores is the immutable durable boundary required by RunRuntime. Commit
// and prepared-effect recovery are both mandatory because every executing
// Effect must be recoverable after its prepare commit; recovery is not an
// optional repository feature discovered in the hot path.
type RunStores struct {
	commits         CommitDecisionStore
	preparedEffects PreparedEffectStore
	digest          harness.Digest
	valid           bool
}

func NewRunStores(commits CommitDecisionStore, preparedEffects PreparedEffectStore) (RunStores, error) {
	if !runStorePortPresent(commits) || !runStorePortPresent(preparedEffects) {
		return RunStores{}, ErrRunStoresInvalid
	}
	return RunStores{
		commits:         commits,
		preparedEffects: preparedEffects,
		digest:          harness.NewDigest([]byte(runStoreCapabilityManifest)),
		valid:           true,
	}, nil
}

func (stores RunStores) Valid() bool {
	return stores.valid && stores.digest.Valid()
}

// CapabilityDigest identifies the non-secret Store contract compiled at
// startup. It hashes capability names and versions only, never implementation
// values, database locators or credentials.
func (stores RunStores) CapabilityDigest() harness.Digest {
	if !stores.Valid() {
		return ""
	}
	return stores.digest
}

func (stores RunStores) CommitDecision(ctx context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	if !stores.Valid() {
		return harness.CommitReceipt{}, ErrRunStoresInvalid
	}
	return stores.commits.CommitDecision(ctx, request)
}

func (stores RunStores) LoadCommittedState(ctx context.Context, namespace, scopeKey string, runID harness.RunID) (harness.CommittedState, bool, error) {
	if !stores.Valid() {
		return harness.CommittedState{}, false, ErrRunStoresInvalid
	}
	return stores.commits.LoadCommittedState(ctx, namespace, scopeKey, runID)
}

func (stores RunStores) LoadPreparedEffects(ctx context.Context, namespace, scopeKey string, runID harness.RunID, effectIDs []harness.EffectID) ([]PreparedEffectRecord, error) {
	if !stores.Valid() {
		return nil, ErrRunStoresInvalid
	}
	return stores.preparedEffects.LoadPreparedEffects(ctx, namespace, scopeKey, runID, effectIDs)
}

func runStorePortPresent(value any) bool {
	if value == nil {
		return false
	}
	ref := reflect.ValueOf(value)
	switch ref.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !ref.IsNil()
	default:
		return true
	}
}

var _ CommitDecisionStore = RunStores{}
var _ PreparedEffectStore = RunStores{}
