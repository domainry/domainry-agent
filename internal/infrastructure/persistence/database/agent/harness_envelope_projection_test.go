package agent

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

func TestHarnessAdmissionProjectsQueryableEnvelopeIdentity(t *testing.T) {
	input, err := harness.FreezeInputSnapshot("enterprise.test.run-input", 2, map[string]any{"message": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	reference := func(key string) harness.SnapshotRef {
		return harness.SnapshotRef{Key: key, Version: "1", Digest: harness.NewDigest([]byte(key))}
	}
	spec, err := harness.NewHarnessSpecSnapshot(reference("agent"), reference("model"), reference("tools"), harness.DisabledMemoryPolicy(), harness.NewDigest([]byte("test-handler")))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := harness.NewRunPolicySnapshot("policy-revision", map[string]any{"max_steps": 4}, harness.DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	supervision, err := harness.NewSupervisionPolicy(harness.JoinPolicyCollectAll, 8, 32, 4, 320)
	if err != nil {
		t.Fatal(err)
	}
	parent := &harness.RunReference{Kind: harness.RunRelationSupervised, Namespace: "conversation", ScopeKey: "scope-parent", RunID: "parent-run", EffectID: "parent-effect", DelegatedCostUnits: 10, Supervision: &supervision}
	envelope, err := harness.NewRunEnvelope("run-one", harness.RunModeDelegated, input, spec, policy, parent)
	if err != nil {
		t.Fatal(err)
	}
	record, err := newHarnessAdmissionRecord(envelope.ID(), &envelope)
	if err != nil {
		t.Fatal(err)
	}
	record.parentRowID = int64(7)
	if err = validateHarnessEnvelopeProjection(
		envelope, record.envelopeJSON,
		sql.NullString{String: record.envelopeDigest, Valid: true}, sql.NullString{String: record.mode, Valid: true},
		sql.NullString{String: record.inputContract, Valid: true}, record.inputVersion,
		sql.NullString{String: record.inputDigest, Valid: true}, sql.NullString{String: record.specDigest, Valid: true},
		sql.NullString{String: record.kernelDigest, Valid: true}, sql.NullString{String: record.handlerDigest, Valid: true},
		sql.NullString{String: record.releaseDigest, Valid: true},
		sql.NullString{String: record.policyRevision, Valid: true}, sql.NullString{String: record.policyDigest, Valid: true},
		record.memoryRead,
		sql.NullString{String: record.relationKind.(string), Valid: true},
		sql.NullString{String: record.parentNamespace.(string), Valid: true}, sql.NullString{String: record.parentScopeKey.(string), Valid: true},
		sql.NullString{String: record.parentRunID.(string), Valid: true}, sql.NullString{String: record.parentEffectID.(string), Valid: true},
		sql.NullInt64{Int64: record.parentRowID.(int64), Valid: true},
		sql.NullString{String: record.joinPolicy.(string), Valid: true}, record.maxDepth, record.maxFanOut, record.maxParallelChildren, record.maxDelegatedCost, record.delegatedCost, record.lineageDepth,
	); err != nil {
		t.Fatal(err)
	}
	if err = validateHarnessEnvelopeProjection(
		envelope, record.envelopeJSON,
		sql.NullString{String: record.envelopeDigest, Valid: true}, sql.NullString{String: record.mode, Valid: true},
		sql.NullString{String: record.inputContract, Valid: true}, record.inputVersion,
		sql.NullString{String: "tampered", Valid: true}, sql.NullString{String: record.specDigest, Valid: true},
		sql.NullString{String: record.kernelDigest, Valid: true}, sql.NullString{String: record.handlerDigest, Valid: true},
		sql.NullString{String: record.releaseDigest, Valid: true},
		sql.NullString{String: record.policyRevision, Valid: true}, sql.NullString{String: record.policyDigest, Valid: true},
		record.memoryRead,
		sql.NullString{String: record.relationKind.(string), Valid: true},
		sql.NullString{String: record.parentNamespace.(string), Valid: true}, sql.NullString{String: record.parentScopeKey.(string), Valid: true},
		sql.NullString{String: record.parentRunID.(string), Valid: true}, sql.NullString{String: record.parentEffectID.(string), Valid: true},
		sql.NullInt64{Int64: record.parentRowID.(int64), Valid: true},
		sql.NullString{String: record.joinPolicy.(string), Valid: true}, record.maxDepth, record.maxFanOut, record.maxParallelChildren, record.maxDelegatedCost, record.delegatedCost, record.lineageDepth,
	); !errors.Is(err, errHarnessEnvelopeProjectionDrift) {
		t.Fatalf("tampered physical Input digest error=%v", err)
	}
	if err = validateHarnessEnvelopeProjection(
		envelope, record.envelopeJSON,
		sql.NullString{String: record.envelopeDigest, Valid: true}, sql.NullString{String: record.mode, Valid: true},
		sql.NullString{String: record.inputContract, Valid: true}, record.inputVersion,
		sql.NullString{String: record.inputDigest, Valid: true}, sql.NullString{String: record.specDigest, Valid: true},
		sql.NullString{String: record.kernelDigest, Valid: true}, sql.NullString{String: record.handlerDigest, Valid: true},
		sql.NullString{String: record.releaseDigest, Valid: true},
		sql.NullString{String: record.policyRevision, Valid: true}, sql.NullString{String: record.policyDigest, Valid: true},
		record.memoryRead,
		sql.NullString{String: record.relationKind.(string), Valid: true},
		sql.NullString{String: record.parentNamespace.(string), Valid: true}, sql.NullString{String: record.parentScopeKey.(string), Valid: true},
		sql.NullString{String: record.parentRunID.(string), Valid: true}, sql.NullString{String: record.parentEffectID.(string), Valid: true},
		sql.NullInt64{Int64: record.parentRowID.(int64), Valid: true},
		sql.NullString{String: record.joinPolicy.(string), Valid: true}, record.maxDepth, record.maxFanOut, record.maxParallelChildren, record.maxDelegatedCost+1, record.delegatedCost, record.lineageDepth,
	); !errors.Is(err, errHarnessEnvelopeProjectionDrift) {
		t.Fatalf("tampered delegated budget projection error=%v", err)
	}
	source := &harness.RunReference{Kind: harness.RunRelationSource, Namespace: "conversation", ScopeKey: "source-scope", RunID: "source-run", EffectID: "source-effect"}
	sourceEnvelope, err := harness.NewRunEnvelope("run-source", harness.RunModeBackground, input, spec, policy, source)
	if err != nil {
		t.Fatal(err)
	}
	sourceRecord, err := newHarnessAdmissionRecord(sourceEnvelope.ID(), &sourceEnvelope)
	if err != nil {
		t.Fatal(err)
	}
	if sourceRecord.relationKind != string(harness.RunRelationSource) || sourceRecord.joinPolicy != nil || sourceRecord.maxDepth != 0 || sourceRecord.maxFanOut != 0 || sourceRecord.maxParallelChildren != 0 || sourceRecord.maxDelegatedCost != 0 || sourceRecord.delegatedCost != 0 || sourceRecord.lineageDepth != 0 {
		t.Fatalf("source relation leaked supervision controls: %+v", sourceRecord)
	}
	if err = validateHarnessEnvelopeProjection(
		sourceEnvelope, sourceRecord.envelopeJSON,
		sql.NullString{String: sourceRecord.envelopeDigest, Valid: true}, sql.NullString{String: sourceRecord.mode, Valid: true},
		sql.NullString{String: sourceRecord.inputContract, Valid: true}, sourceRecord.inputVersion,
		sql.NullString{String: sourceRecord.inputDigest, Valid: true}, sql.NullString{String: sourceRecord.specDigest, Valid: true},
		sql.NullString{String: sourceRecord.kernelDigest, Valid: true}, sql.NullString{String: sourceRecord.handlerDigest, Valid: true},
		sql.NullString{String: sourceRecord.releaseDigest, Valid: true},
		sql.NullString{String: sourceRecord.policyRevision, Valid: true}, sql.NullString{String: sourceRecord.policyDigest, Valid: true},
		sourceRecord.memoryRead,
		sql.NullString{String: sourceRecord.relationKind.(string), Valid: true},
		sql.NullString{String: sourceRecord.parentNamespace.(string), Valid: true}, sql.NullString{String: sourceRecord.parentScopeKey.(string), Valid: true},
		sql.NullString{String: sourceRecord.parentRunID.(string), Valid: true}, sql.NullString{String: sourceRecord.parentEffectID.(string), Valid: true},
		sql.NullInt64{},
		sql.NullString{}, sourceRecord.maxDepth, sourceRecord.maxFanOut, sourceRecord.maxParallelChildren, sourceRecord.maxDelegatedCost, sourceRecord.delegatedCost, sourceRecord.lineageDepth,
	); err != nil {
		t.Fatal(err)
	}
}
