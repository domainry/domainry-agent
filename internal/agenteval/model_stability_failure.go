package agenteval

import (
	"errors"
	"fmt"
)

const ModelStabilityFailureVersion = "agenteval-model-stability-failure-3"

// ModelStabilityFailureEvidence is the bounded artifact written when a live
// repeated evaluation stops early. The full cause still returns to the caller;
// this detached record keeps only code-owned coordinates so credentials or
// provider response text cannot leak into a committed evidence directory.
type ModelStabilityFailureEvidence struct {
	Version                  string                      `json:"version"`
	Status                   string                      `json:"status"`
	Plan                     ModelStabilityPlanIdentity  `json:"plan"`
	FailureCode              string                      `json:"failure_code"`
	Stage                    string                      `json:"stage"`
	FailedRepeat             int                         `json:"failed_repeat,omitempty"`
	CompletedRepeats         int                         `json:"completed_repeats"`
	RequiredRepeats          int                         `json:"required_repeats"`
	PrimarySuiteSHA256       string                      `json:"primary_suite_sha256,omitempty"`
	InterruptedProviderCalls []ExternalProviderCallBatch `json:"interrupted_provider_calls,omitempty"`
}

func NewModelStabilityFailureEvidence(execution ModelStabilityExecution, requiredRepeats int, primarySuiteSHA256 string, cause error) (ModelStabilityFailureEvidence, error) {
	if cause == nil || requiredRepeats < 1 || execution.CompletedRepeats < 0 || execution.CompletedRepeats > requiredRepeats {
		return ModelStabilityFailureEvidence{}, fmt.Errorf("model stability failure coordinates are invalid")
	}
	if err := execution.PlanIdentity.Validate(); err != nil {
		return ModelStabilityFailureEvidence{}, fmt.Errorf("model stability failure Plan identity: %w", err)
	}
	var runFailure *ModelStabilityRunError
	if !errors.As(cause, &runFailure) || runFailure == nil || runFailure.Stage == "" || runFailure.Repeat < 0 || runFailure.Repeat > requiredRepeats {
		return ModelStabilityFailureEvidence{}, fmt.Errorf("model stability failure cause is not classifiable")
	}
	if execution.CompletedRepeats == 0 {
		if primarySuiteSHA256 != "" {
			return ModelStabilityFailureEvidence{}, fmt.Errorf("model stability failure has an unexpected primary suite digest")
		}
	} else if !validSHA256(primarySuiteSHA256) {
		return ModelStabilityFailureEvidence{}, fmt.Errorf("model stability failure primary suite digest is invalid")
	}
	interrupted, err := modelStabilityInterruptedProviderCalls(execution.PlanIdentity, runFailure.Repeat, execution.InterruptedProviderCalls)
	if err != nil {
		return ModelStabilityFailureEvidence{}, fmt.Errorf("model stability failure Provider evidence: %w", err)
	}
	return ModelStabilityFailureEvidence{
		Version: ModelStabilityFailureVersion, Status: "failed", Plan: execution.PlanIdentity,
		FailureCode: "model_stability_" + runFailure.Stage + "_failed", Stage: runFailure.Stage,
		FailedRepeat: runFailure.Repeat, CompletedRepeats: execution.CompletedRepeats,
		RequiredRepeats: requiredRepeats, PrimarySuiteSHA256: primarySuiteSHA256, InterruptedProviderCalls: interrupted,
	}, nil
}
