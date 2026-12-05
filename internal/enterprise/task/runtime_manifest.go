package task

import (
	"fmt"

	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// EffectRuntimeSpecDigest compiles the Task Handler manifest without runtime
// host objects. Public admission can therefore freeze the exact capability
// digest before deferred Host binding, while BindHost later proves that the
// concrete registry produces the same digest.
func EffectRuntimeSpecDigest() (harness.Digest, error) {
	descriptors := make([]harnessports.EffectDescriptor, 0, 4)
	for _, compile := range []func() (harnessports.EffectDescriptor, error){
		providerEffectDescriptor, providerCancelEffectDescriptor, memorySnapshotEffectDescriptor, memoryCandidateEffectDescriptor,
	} {
		descriptor, err := compile()
		if err != nil {
			return "", err
		}
		descriptors = append(descriptors, descriptor)
	}
	registry, err := harnessports.NewEffectRegistrySnapshot(descriptors...)
	if err != nil {
		return "", fmt.Errorf("compile Task Effect Handler manifest: %w", err)
	}
	extensions, err := execution.EmptyEffectExtensionPipeline()
	if err != nil {
		return "", fmt.Errorf("compile empty Task Effect extension pipeline: %w", err)
	}
	return execution.CompileEffectRuntimeSpecDigest(registry, extensions.Digest())
}

func providerEffectDescriptor() (harnessports.EffectDescriptor, error) {
	return harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindModel, HandlerKey: ProviderEffectHandlerKey, Version: providerEffectVersion,
		ResourceClass: "task.provider", Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyReconcile,
		CommitPoint: "provider_request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true,
	})
}

func providerCancelEffectDescriptor() (harnessports.EffectDescriptor, error) {
	return harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindReconciliation, HandlerKey: ProviderCancelEffectHandlerKey, Version: providerCancelEffectVersion,
		ResourceClass: "task.provider.cancel", Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyReconcile,
		CommitPoint: "provider_cancel_request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true,
	})
}

func memorySnapshotEffectDescriptor() (harnessports.EffectDescriptor, error) {
	return harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindMemory, HandlerKey: MemorySnapshotEffectHandlerKey, Version: memorySnapshotEffectVersion,
		ResourceClass: "memory.snapshot", Mutability: harnessports.EffectMutabilityRead, Idempotency: harnessports.EffectIdempotencyNatural,
		CommitPoint: "snapshot_frozen", Cancellation: harnessports.EffectCancellationCooperative, Timeout: harnessports.EffectTimeoutFailedBeforeCommit,
		Cacheable: true,
	})
}

func memoryCandidateEffectDescriptor() (harnessports.EffectDescriptor, error) {
	return harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindMemory, HandlerKey: MemoryCandidateEffectHandlerKey, Version: memoryCandidateEffectVersion,
		ResourceClass: "memory.candidates", Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyKey,
		CommitPoint: "candidate_batch_submitted", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true,
	})
}
