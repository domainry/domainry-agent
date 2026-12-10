package execution

import (
	"context"
	"errors"
)

var ErrStepLoopInvalid = errors.New("step loop invalid")

// StepLoop owns bounded, cancellation-aware Agent iteration. Product
// applications supply one step of behavior and decide when their terminal
// contract is complete; they do not own the generic loop or its budget.
type StepLoop struct {
	maxSteps int
}

func NewStepLoop(maxSteps int) (StepLoop, error) {
	if maxSteps < 1 {
		return StepLoop{}, ErrStepLoopInvalid
	}
	return StepLoop{maxSteps: maxSteps}, nil
}

// Run executes steps in stable zero-based order. A callback result of true
// completes the loop. Exhaustion is reported as completed=false so the caller
// can translate the generic budget outcome into its public failure contract.
func (loop StepLoop) Run(ctx context.Context, step func(context.Context, int) (bool, error)) (bool, error) {
	if ctx == nil || step == nil || loop.maxSteps < 1 {
		return false, ErrStepLoopInvalid
	}
	for number := 0; number < loop.maxSteps; number++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		complete, err := step(ctx, number)
		if err != nil || complete {
			return complete, err
		}
	}
	return false, nil
}
