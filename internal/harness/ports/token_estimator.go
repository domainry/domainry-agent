package ports

import (
	"fmt"
)

// TokenEstimate is an immutable, side-effect-free measurement of the exact
// provider payload selected for a Model call. A non-exact token count must be
// a proven upper bound; callers use it for admission and reservation, never as
// observed usage.
type TokenEstimate struct {
	serializedBytes      int
	inputTokenUpperBound int
	exactTokenizer       bool
}

func NewTokenEstimate(serializedBytes, inputTokenUpperBound int, exactTokenizer bool) (TokenEstimate, error) {
	if serializedBytes < 1 || inputTokenUpperBound < 1 {
		return TokenEstimate{}, fmt.Errorf("model token estimate requires positive serialized bytes and input tokens")
	}
	return TokenEstimate{serializedBytes: serializedBytes, inputTokenUpperBound: inputTokenUpperBound, exactTokenizer: exactTokenizer}, nil
}

func (estimate TokenEstimate) Valid() bool {
	return estimate.serializedBytes > 0 && estimate.inputTokenUpperBound > 0
}
func (estimate TokenEstimate) SerializedBytes() int      { return estimate.serializedBytes }
func (estimate TokenEstimate) InputTokenUpperBound() int { return estimate.inputTokenUpperBound }
func (estimate TokenEstimate) ExactTokenizer() bool      { return estimate.exactTokenizer }

// ModelContextWindow combines the independent transport-byte and model-token
// limits used to admit one call. Output and continuation reservations are
// explicit so an input cannot consume capacity required to finish the turn or
// carry its opaque reasoning state into the next step.
type ModelContextWindow struct {
	byteLimit, tokenLimit                            int
	inputBytes, inputTokenUpperBound                 int
	reservedOutputTokens, reservedContinuationTokens int
}

func NewModelContextWindow(byteLimit, tokenLimit int, estimate TokenEstimate, outputTokens, continuationTokens int) (ModelContextWindow, error) {
	if byteLimit < 1 || tokenLimit < 0 || !estimate.Valid() || outputTokens < 0 || continuationTokens < 0 {
		return ModelContextWindow{}, fmt.Errorf("invalid model context window")
	}
	if tokenLimit > 0 && outputTokens < 1 {
		return ModelContextWindow{}, fmt.Errorf("token-bounded model context requires an output token reservation")
	}
	return ModelContextWindow{
		byteLimit: byteLimit, tokenLimit: tokenLimit,
		inputBytes: estimate.SerializedBytes(), inputTokenUpperBound: estimate.InputTokenUpperBound(),
		reservedOutputTokens: outputTokens, reservedContinuationTokens: continuationTokens,
	}, nil
}

func (window ModelContextWindow) ByteLimit() int            { return window.byteLimit }
func (window ModelContextWindow) TokenLimit() int           { return window.tokenLimit }
func (window ModelContextWindow) InputBytes() int           { return window.inputBytes }
func (window ModelContextWindow) InputTokenUpperBound() int { return window.inputTokenUpperBound }
func (window ModelContextWindow) ReservedOutputTokens() int { return window.reservedOutputTokens }
func (window ModelContextWindow) ReservedContinuationTokens() int {
	return window.reservedContinuationTokens
}
func (window ModelContextWindow) Fits() bool {
	if window.byteLimit < 1 || window.inputBytes > window.byteLimit {
		return false
	}
	if window.tokenLimit == 0 {
		return true
	}
	consumed := int64(window.inputTokenUpperBound) + int64(window.reservedOutputTokens) + int64(window.reservedContinuationTokens)
	return consumed <= int64(window.tokenLimit)
}
