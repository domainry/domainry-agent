package harness

import (
	"encoding/json"
	"testing"
)

func TestExtensionDescriptorFreezesRoleAndFailureContract(t *testing.T) {
	policy, err := NewExtensionDescriptor(ExtensionDescriptorSpec{
		Key: "tenant-capability", Version: "2", ConfigurationVersion: "policy-7", Order: 10,
		Kind: ExtensionKindPolicy, Criticality: ExtensionCriticalityCritical,
		FailureMode: ExtensionFailureFailClosed, Determinism: ExtensionDeterministic,
		Stage: ExtensionStageEffectAdmission,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	var restored ExtensionDescriptor
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if !restored.Valid() || restored.Digest() != policy.Digest() || restored.Key() != policy.Key() || restored.ConfigurationVersion() != policy.ConfigurationVersion() {
		t.Fatalf("restored descriptor drifted: %+v", restored)
	}

	invalid := []ExtensionDescriptorSpec{
		{Key: "observer-as-policy", Version: "1", ConfigurationVersion: "1", Kind: ExtensionKindPolicy, Criticality: ExtensionCriticalityNonCritical, FailureMode: ExtensionFailureRecord, Determinism: ExtensionDeterministic, Stage: ExtensionStageEffectSettled},
		{Key: "policy-as-observer", Version: "1", ConfigurationVersion: "1", Kind: ExtensionKindObserver, Criticality: ExtensionCriticalityCritical, FailureMode: ExtensionFailureFailClosed, Determinism: ExtensionDeterministic, Stage: ExtensionStageEffectAdmission},
		{Key: "critical-observer", Version: "1", ConfigurationVersion: "1", Kind: ExtensionKindObserver, Criticality: ExtensionCriticalityCritical, FailureMode: ExtensionFailureMode("fail_operation"), Determinism: ExtensionIdempotent, Stage: ExtensionStageEffectSettled},
		{Key: "mutable-observer", Version: "1", ConfigurationVersion: "1", Kind: ExtensionKindObserver, Criticality: ExtensionCriticalityNonCritical, FailureMode: ExtensionFailureRecord, Stage: ExtensionStageEffectSettled},
	}
	for _, spec := range invalid {
		if _, err = NewExtensionDescriptor(spec); err == nil {
			t.Fatalf("invalid extension contract was accepted: %+v", spec)
		}
	}
}
