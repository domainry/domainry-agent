package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-agent/internal/observability"
)

var (
	ErrEffectHandlerPanic     = errors.New("effect handler panic")
	ErrEffectBoundaryExceeded = errors.New("effect execution boundary exceeded")
)

const maximumEffectBatchBytes int64 = 64 << 20

type effectHandlerCallResult[T any] struct {
	value T
	err   error
}

// invokeEffectHandler is the single supervised Adapter boundary. A Handler
// runs with the immutable descriptor deadline. If it ignores cancellation the
// Worker still returns; its permit remains occupied until that goroutine exits,
// containing the damage to one resource pool instead of releasing a false slot.
func invokeEffectHandler[T any](ctx context.Context, descriptor harnessports.EffectDescriptor, operation string, permit *effectResourcePermit, call func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		if permit != nil {
			permit.release()
		}
		return zero, err
	}
	if !descriptor.Valid() || call == nil || permit == nil {
		if permit != nil {
			permit.release()
		}
		return zero, ErrEffectDispatcherInvalid
	}
	timeout := time.Duration(descriptor.ExecutionBoundary().TimeoutMilliseconds()) * time.Millisecond
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	completed := make(chan effectHandlerCallResult[T], 1)
	go func() {
		defer permit.release()
		defer func() {
			if recover() != nil {
				completed <- effectHandlerCallResult[T]{err: fmt.Errorf("%w: %s", ErrEffectHandlerPanic, operation)}
			}
		}()
		value, err := call(callCtx)
		completed <- effectHandlerCallResult[T]{value: value, err: err}
	}()
	select {
	case result := <-completed:
		cancel()
		return result.value, result.err
	case <-callCtx.Done():
		cause := callCtx.Err()
		// A cooperative Handler commonly observes the same deadline and
		// immediately returns a typed, sanitized receipt. Give that already
		// cancelled call a tiny bounded settlement window so the Dispatcher
		// does not race the Handler and discard its durable failure evidence.
		// A cancellation-ignoring Handler still cannot hold the Worker: this
		// window is capped independently of the Handler's declared timeout.
		settlementWindow := min(10*time.Millisecond, max(time.Millisecond, timeout/10))
		if ctx.Err() != nil {
			// Parent cancellation is different from a Handler exhausting its own
			// deadline: a cooperative write may already hold a definitive receipt
			// and only needs the cancel signal to flush it. Keep this bounded so an
			// ignoring Handler cannot retain the Worker, but do not race a normal Go
			// scheduler quantum and turn a known late success into "uncertain".
			settlementWindow = 100 * time.Millisecond
		}
		settlementTimer := time.NewTimer(settlementWindow)
		defer settlementTimer.Stop()
		select {
		case result := <-completed:
			cancel()
			return result.value, result.err
		case <-settlementTimer.C:
		}
		cancel()
		return zero, fmt.Errorf("%w: %s: %w", ErrEffectBoundaryExceeded, operation, cause)
	}
}

func invokeEffectHandlerWithEvidence[T any](ctx context.Context, descriptor harnessports.EffectDescriptor, prepared []harness.PreparedEffect, operation string, permit *effectResourcePermit, call func(context.Context) (T, error)) (T, error) {
	callCtx, err := effectHandlerContext(ctx, descriptor, prepared)
	if err != nil {
		var zero T
		if permit != nil {
			permit.release()
		}
		return zero, fmt.Errorf("compile %s Effect trace evidence: %w", operation, err)
	}
	return invokeEffectHandler(callCtx, descriptor, operation, permit, call)
}

func releaseEffectResourcePermits(permits []*effectResourcePermit) {
	for _, permit := range permits {
		permit.release()
	}
}

func effectHandlerContext(ctx context.Context, descriptor harnessports.EffectDescriptor, prepared []harness.PreparedEffect) (context.Context, error) {
	digest := ""
	if len(prepared) == 1 {
		digest = string(prepared[0].Authorization().Digest())
	} else if len(prepared) > 1 {
		joined := make([]byte, 0, len(prepared)*65)
		for _, effect := range prepared {
			joined = append(joined, effect.Authorization().Digest()...)
			joined = append(joined, 0)
		}
		digest = string(harness.NewDigest(joined))
	}
	var err error
	ctx, err = observability.WithEffectBoundary(ctx, string(descriptor.ResourcePool()), descriptor.ResourceClass(), digest)
	if err != nil {
		return nil, err
	}
	evidenceSpec := observability.TraceEvidenceSpec{PolicyDigest: digest}
	if descriptor.Kind() == harness.EffectKindModel {
		evidenceSpec.ModelDigest = string(descriptor.Digest())
	} else {
		evidenceSpec.ToolDigest = string(descriptor.Digest())
	}
	if digest != "" {
		evidenceSpec.AuthorizationDecisionID = observability.ContentReference("authorization", digest)
	}
	lineage := make([]byte, 0, len(prepared)*65)
	completeLineage := len(prepared) > 0
	for _, effect := range prepared {
		identity := effect.Request().CacheIdentity
		if identity == nil {
			completeLineage = false
			break
		}
		lineage = append(lineage, identity.LineageDigest()...)
		lineage = append(lineage, 0)
	}
	if completeLineage {
		if len(prepared) == 1 {
			evidenceSpec.SourceLineageDigest = string(prepared[0].Request().CacheIdentity.LineageDigest())
		} else {
			evidenceSpec.SourceLineageDigest = string(harness.NewDigest(lineage))
		}
	}
	evidence, err := observability.NewTraceEvidence(evidenceSpec)
	if err != nil {
		return nil, err
	}
	return observability.WithTraceEvidence(ctx, evidence), nil
}

func validateEffectRequestBoundary(request harness.EffectRequest, descriptor harnessports.EffectDescriptor) error {
	if !request.Valid() || !descriptor.Valid() {
		return ErrEffectDispatcherInvalid
	}
	if len(request.Input.Payload()) > descriptor.ExecutionBoundary().MaxInputBytes() {
		return newEffectPreHandlerBoundaryError("effect_input_limit_exceeded", ErrEffectBoundaryExceeded)
	}
	return nil
}

func validatePreparedEffectBoundary(prepared harness.PreparedEffect, descriptor harnessports.EffectDescriptor) error {
	if !descriptor.Accepts(prepared) {
		return ErrEffectBatchResultInvalid
	}
	boundary := descriptor.ExecutionBoundary()
	if len(prepared.Request().Input.Payload()) > boundary.MaxInputBytes() {
		return newEffectPreHandlerBoundaryError("effect_input_limit_exceeded", ErrEffectBoundaryExceeded)
	}
	if len(prepared.Authorization().Payload()) > boundary.MaxAuthorizationBytes() {
		return newEffectPreHandlerBoundaryError("effect_authorization_limit_exceeded", ErrEffectBoundaryExceeded)
	}
	if authorizationContainsCredentialMaterial(prepared.Authorization()) {
		return newEffectPreHandlerBoundaryError("effect_authorization_secret_material", ErrEffectBoundaryExceeded)
	}
	if len(prepared.Plan().Payload()) > boundary.MaxPlanBytes() {
		return newEffectPreHandlerBoundaryError("effect_plan_limit_exceeded", ErrEffectBoundaryExceeded)
	}
	return nil
}

func authorizationContainsCredentialMaterial(snapshot harness.InputSnapshot) bool {
	var value any
	if err := json.Unmarshal(snapshot.Payload(), &value); err != nil {
		return true
	}
	return containsCredentialMaterial(value)
}

func containsCredentialMaterial(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			normalizedKey := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
			switch normalizedKey {
			case "credential", "execution_credential", "access_token", "refresh_token", "api_key", "password", "secret", "cookie":
				text, stringValue := child.(string)
				if child != nil && (!stringValue || strings.TrimSpace(text) != "") {
					return true
				}
			}
			if containsCredentialMaterial(child) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if containsCredentialMaterial(child) {
				return true
			}
		}
	}
	return false
}

func validatePreparedEffectBatchBoundary(values []harness.PreparedEffect, descriptor harnessports.EffectDescriptor) error {
	var total int64
	for _, prepared := range values {
		if err := validatePreparedEffectBoundary(prepared, descriptor); err != nil {
			return err
		}
		total += int64(len(prepared.Request().Input.Payload()) + len(prepared.Authorization().Payload()) + len(prepared.Plan().Payload()))
		if total > maximumEffectBatchBytes {
			return newEffectPreHandlerBoundaryError("effect_batch_input_limit_exceeded", ErrEffectBoundaryExceeded)
		}
	}
	return nil
}

func validateEffectResultBoundary(result harnessports.EffectResult, descriptor harnessports.EffectDescriptor) error {
	if !result.Valid() || !descriptor.Valid() {
		return ErrEffectBatchResultInvalid
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("%w: encode Handler result: %w", ErrEffectBatchResultInvalid, err)
	}
	if len(result.Receipt().Payload()) > descriptor.ExecutionBoundary().MaxResultBytes() || len(raw) > descriptor.ExecutionBoundary().MaxResultBytes() {
		return fmt.Errorf("%w: %w", ErrEffectBatchResultInvalid, ErrEffectBoundaryExceeded)
	}
	return nil
}

func validateEffectResultBatchBoundary(values []harnessports.EffectExecutionOutcome, descriptor harnessports.EffectDescriptor) error {
	var total int64
	for _, outcome := range values {
		if outcome.Err != nil {
			continue
		}
		if err := validateEffectResultBoundary(outcome.Result, descriptor); err != nil {
			return err
		}
		raw, err := json.Marshal(outcome.Result)
		if err != nil {
			return fmt.Errorf("%w: encode batch Handler result: %w", ErrEffectBatchResultInvalid, err)
		}
		total += int64(len(raw))
		if total > maximumEffectBatchBytes {
			return fmt.Errorf("%w: %w", ErrEffectBatchResultInvalid, ErrEffectBoundaryExceeded)
		}
	}
	return nil
}

func newEffectPreHandlerBoundaryError(code string, cause error) error {
	failure, err := harness.NewEffectFailure(harness.FailureClassInvalidContract, code)
	if err != nil {
		return errors.Join(cause, err)
	}
	classified, err := harnessports.NewClassifiedEffectError(harness.EffectOutcomeFailed, failure, cause)
	if err != nil {
		return errors.Join(cause, err)
	}
	return classified
}
