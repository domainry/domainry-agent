package agent

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/domainry/domainry-agent/internal/harness"
)

var errHarnessEnvelopeProjectionDrift = errors.New("Harness envelope physical projection drift")

func validateHarnessEnvelopeProjection(
	envelope harness.RunEnvelope,
	raw []byte,
	envelopeDigest, mode, inputContract sql.NullString,
	inputVersion int64,
	inputDigest, specDigest, kernelDigest, handlerDigest, releaseDigest, policyRevision, policyDigest sql.NullString,
	memoryRead bool,
	relationKind, parentNamespace, parentScopeKey, parentRunID, parentEffectID sql.NullString,
	parentRowID sql.NullInt64,
	joinPolicy sql.NullString,
	maxDepth, maxFanOut, maxParallelChildren, maxDelegatedCost, delegatedCost, lineageDepth int64,
) error {
	if envelope.Validate() != nil || !envelopeDigest.Valid || envelopeDigest.String != string(harness.NewDigest(raw)) ||
		!mode.Valid || mode.String != string(envelope.Mode()) {
		return fmt.Errorf("validate Harness envelope identity: %w", errHarnessEnvelopeProjectionDrift)
	}
	input, spec, policy := envelope.Input(), envelope.Spec(), envelope.Policy()
	if !inputContract.Valid || inputContract.String != input.Contract() || inputVersion != int64(input.Version()) ||
		!inputDigest.Valid || inputDigest.String != string(input.Digest()) ||
		!specDigest.Valid || specDigest.String != string(spec.Digest()) ||
		!kernelDigest.Valid || kernelDigest.String != string(spec.KernelDigest()) ||
		!handlerDigest.Valid || handlerDigest.String != string(spec.HandlerDigest()) ||
		!releaseDigest.Valid || releaseDigest.String != string(spec.ReleaseDigest()) ||
		!policyRevision.Valid || policyRevision.String != policy.Revision() ||
		!policyDigest.Valid || policyDigest.String != string(policy.Digest()) ||
		memoryRead != policy.MemoryPolicy().Read {
		return fmt.Errorf("validate Harness envelope snapshot identity: %w", errHarnessEnvelopeProjectionDrift)
	}
	parent := envelope.Parent()
	if parent == nil {
		if relationKind.Valid || parentNamespace.Valid || parentScopeKey.Valid || parentRunID.Valid || parentEffectID.Valid || parentRowID.Valid || joinPolicy.Valid || maxDepth != 0 || maxFanOut != 0 || maxParallelChildren != 0 || maxDelegatedCost != 0 || delegatedCost != 0 || lineageDepth != 0 {
			return fmt.Errorf("validate absent Harness parent identity: %w", errHarnessEnvelopeProjectionDrift)
		}
		return nil
	}
	if !relationKind.Valid || relationKind.String != string(parent.Kind) || !parentNamespace.Valid || parentNamespace.String != parent.Namespace ||
		!parentScopeKey.Valid || parentScopeKey.String != parent.ScopeKey || !parentRunID.Valid || parentRunID.String != string(parent.RunID) ||
		!parentEffectID.Valid || parentEffectID.String != string(parent.EffectID) {
		return fmt.Errorf("validate Harness parent identity: %w", errHarnessEnvelopeProjectionDrift)
	}
	if parent.Kind == harness.RunRelationSource {
		if parent.Supervision != nil || parent.DelegatedCostUnits != 0 || parentRowID.Valid || joinPolicy.Valid || maxDepth != 0 || maxFanOut != 0 || maxParallelChildren != 0 || maxDelegatedCost != 0 || delegatedCost != 0 || lineageDepth != 0 {
			return fmt.Errorf("validate Harness source relation: %w", errHarnessEnvelopeProjectionDrift)
		}
		return nil
	}
	if parent.Supervision == nil || !parentRowID.Valid || parentRowID.Int64 < 1 || !joinPolicy.Valid || joinPolicy.String != string(parent.Supervision.JoinPolicy()) || maxDepth != int64(parent.Supervision.MaxDepth()) ||
		maxFanOut != int64(parent.Supervision.MaxFanOut()) || maxParallelChildren != int64(parent.Supervision.MaxParallelChildren()) ||
		maxDelegatedCost != parent.Supervision.MaxDelegatedCostUnits() || delegatedCost != parent.DelegatedCostUnits || lineageDepth < 1 || lineageDepth > maxDepth {
		return fmt.Errorf("validate Harness supervision relation: %w", errHarnessEnvelopeProjectionDrift)
	}
	return nil
}
