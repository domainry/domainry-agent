package agenteval

import (
	"errors"
	"fmt"
)

// InterruptedRunProviderCallError preserves a redacted Provider-call batch
// when a Driver cannot produce a terminal durable Run. The batch is diagnostic
// evidence only: it must never be converted into Run usage or a scored Suite.
type InterruptedRunProviderCallError struct {
	cause error
	batch ExternalProviderCallBatch
}

func NewInterruptedRunProviderCallError(cause error, batch ExternalProviderCallBatch) (*InterruptedRunProviderCallError, error) {
	if cause == nil {
		return nil, fmt.Errorf("interrupted Run Provider cause is required")
	}
	if err := validateExternalProviderCallBatch(batch); err != nil {
		return nil, fmt.Errorf("validate interrupted Run Provider calls: %w", err)
	}
	return &InterruptedRunProviderCallError{cause: cause, batch: cloneExternalProviderCallBatch(batch)}, nil
}

func (failure *InterruptedRunProviderCallError) Error() string {
	if failure == nil || failure.cause == nil {
		return "evaluation Driver failed after Provider calls"
	}
	return failure.cause.Error()
}

func (failure *InterruptedRunProviderCallError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func (failure *InterruptedRunProviderCallError) ProviderCallBatch() ExternalProviderCallBatch {
	if failure == nil {
		return ExternalProviderCallBatch{}
	}
	return cloneExternalProviderCallBatch(failure.batch)
}

func interruptedRunProviderCallBatch(cause error) (ExternalProviderCallBatch, bool) {
	var failure *InterruptedRunProviderCallError
	if !errors.As(cause, &failure) || failure == nil {
		return ExternalProviderCallBatch{}, false
	}
	return failure.ProviderCallBatch(), true
}
