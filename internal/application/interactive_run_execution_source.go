package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	workerplatform "github.com/domainry/domainry-foundation/worker"
)

type interactiveRunExecutionState interface {
	agentpersistence.AgentInteractiveStateService
	ClaimInteractiveRun(context.Context, string, string, string, time.Duration) (enterpriseinteractive.RunClaim, bool, error)
	ClaimNextInteractiveRun(context.Context, string, time.Duration) (enterpriseinteractive.RunClaim, bool, error)
	HeartbeatInteractiveRun(context.Context, enterpriseinteractive.RunClaim, time.Duration) (bool, error)
	startInteractiveKernel(context.Context, agentmodel.AgentInteractiveRun) error
}

type interactiveRunExecutionSourceAdapter struct {
	service       *InteractiveExecutionService
	state         interactiveRunExecutionState
	workerID      string
	leaseTTL      time.Duration
	validator     activeHarnessRuntimeValidator
	validationErr error

	wakeMu sync.Mutex
	wake   func(RunExecutionLocator)

	waitMu  sync.Mutex
	waiters map[string]map[chan struct{}]struct{}
}

func NewInteractiveRunExecutionSource(service *InteractiveExecutionService) RunExecutionSource {
	if service == nil || service.runSource == nil {
		return &interactiveRunExecutionSourceAdapter{}
	}
	return service.runSource
}

func (*interactiveRunExecutionSourceAdapter) Name() string { return interactiveRunExecutionSource }

func (source *interactiveRunExecutionSourceAdapter) BindRunExecutionWake(wake func(RunExecutionLocator)) error {
	if source == nil || wake == nil {
		return fmt.Errorf("Interactive Run execution wake binding is incomplete")
	}
	source.wakeMu.Lock()
	defer source.wakeMu.Unlock()
	if source.wake != nil {
		return fmt.Errorf("Interactive Run execution wake is already bound")
	}
	source.wake = wake
	return nil
}

func (source *interactiveRunExecutionSourceAdapter) ValidateActiveRuns(ctx context.Context) error {
	if source == nil || source.state == nil || source.service == nil {
		return fmt.Errorf("Interactive Run execution source is unavailable")
	}
	if source.validationErr != nil {
		return source.validationErr
	}
	if source.validator == nil {
		return fmt.Errorf("Interactive Run Runtime validator is unavailable")
	}
	return source.validator.ValidateActiveHarnessRuntime(ctx, interactiveRunExecutionSource, agentharness.CurrentKernelDigest(), source.service.HarnessHandlerDigest())
}

func (source *interactiveRunExecutionSourceAdapter) Wake(tenantID, runID string) {
	if source == nil {
		return
	}
	source.wakeMu.Lock()
	wake := source.wake
	source.wakeMu.Unlock()
	if wake != nil {
		wake(RunExecutionLocator{Source: interactiveRunExecutionSource, TenantID: strings.TrimSpace(tenantID), RunID: strings.TrimSpace(runID)})
	}
}

func (source *interactiveRunExecutionSourceAdapter) Recover(ctx context.Context) (workerplatform.TickResult, error) {
	if source == nil || source.state == nil || source.service == nil {
		return workerplatform.TickResult{}, nil
	}
	claim, found, err := source.state.ClaimNextInteractiveRun(ctx, source.workerID, source.leaseTTL)
	if err != nil || !found {
		return workerplatform.TickResult{}, err
	}
	_, err = source.executeClaim(ctx, claim)
	return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, err
}

func (source *interactiveRunExecutionSourceAdapter) Execute(ctx context.Context, locator RunExecutionLocator) (workerplatform.TickResult, error) {
	_, found, err := source.executeExact(ctx, locator)
	if !found {
		return workerplatform.TickResult{}, err
	}
	return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, err
}

func (source *interactiveRunExecutionSourceAdapter) executeExact(ctx context.Context, locator RunExecutionLocator) (InteractiveExecutionResult, bool, error) {
	if source == nil || source.state == nil || source.service == nil {
		return InteractiveExecutionResult{}, false, unavailable("agent.interactive.execution_source_unavailable")
	}
	claim, found, err := source.state.ClaimInteractiveRun(ctx, strings.TrimSpace(locator.TenantID), strings.TrimSpace(locator.RunID), source.workerID, source.leaseTTL)
	if err != nil || !found {
		return InteractiveExecutionResult{}, found, err
	}
	result, err := source.executeClaim(ctx, claim)
	return result, true, err
}

func (source *interactiveRunExecutionSourceAdapter) executeClaim(ctx context.Context, claim enterpriseinteractive.RunClaim) (result InteractiveExecutionResult, returnErr error) {
	defer source.notify(claim.Run.ID)
	if !claim.Valid() {
		return InteractiveExecutionResult{}, fmt.Errorf("Interactive Run claim is invalid")
	}
	spec, err := enterpriseinteractive.DecodeRunEnvelope(claim.Envelope)
	if err != nil {
		return InteractiveExecutionResult{}, fmt.Errorf("decode claimed Interactive Run %q: %w", claim.Run.ID, err)
	}
	timeout := time.Duration(spec.ExecutionLimits.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	guard, err := agentexecution.NewRunLeaseGuard(ctx, agentexecution.RunLeaseGuardSpec{
		LeaseTTL: source.leaseTTL, RenewalTimeout: agentexecution.LeaseRenewalTimeout(source.leaseTTL), RunTimeout: timeout,
	}, func(heartbeatCtx context.Context) (bool, error) {
		return source.state.HeartbeatInteractiveRun(heartbeatCtx, claim, source.leaseTTL)
	})
	if err != nil {
		return InteractiveExecutionResult{}, fmt.Errorf("guard Interactive Run %q lease: %w", claim.Run.ID, err)
	}
	defer func() { returnErr = errors.Join(returnErr, guard.Close()) }()
	claimedCtx := withInteractiveRunClaim(guard.Context(), claim)
	if err = source.state.startInteractiveKernel(claimedCtx, claim.Run); err != nil {
		return InteractiveExecutionResult{}, fmt.Errorf("start claimed Interactive Run %q: %w", claim.Run.ID, err)
	}
	return source.service.executeClaimedInteractive(claimedCtx, claim, spec)
}

func (source *interactiveRunExecutionSourceAdapter) registerWaiter(runID string) (<-chan struct{}, func()) {
	channel := make(chan struct{})
	runID = strings.TrimSpace(runID)
	source.waitMu.Lock()
	if source.waiters == nil {
		source.waiters = map[string]map[chan struct{}]struct{}{}
	}
	if source.waiters[runID] == nil {
		source.waiters[runID] = map[chan struct{}]struct{}{}
	}
	source.waiters[runID][channel] = struct{}{}
	source.waitMu.Unlock()
	return channel, func() {
		source.waitMu.Lock()
		if values := source.waiters[runID]; values != nil {
			delete(values, channel)
			if len(values) == 0 {
				delete(source.waiters, runID)
			}
		}
		source.waitMu.Unlock()
	}
}

func (source *interactiveRunExecutionSourceAdapter) notify(runID string) {
	source.waitMu.Lock()
	values := source.waiters[strings.TrimSpace(runID)]
	delete(source.waiters, strings.TrimSpace(runID))
	for channel := range values {
		close(channel)
	}
	source.waitMu.Unlock()
}
