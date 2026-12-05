package agentevalsqlite

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/agenteval"
)

func TestEvaluationConversationOutputLimitSeparatesCallAndRunBudgets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		runTokens  int64
		wantTokens int
		wantBytes  int
	}{
		{name: "aggregate budget is capped per call", runTokens: 32_000, wantTokens: 8_000, wantBytes: 32_000},
		{name: "smaller aggregate budget remains the call limit", runTokens: 4_096, wantTokens: 4_096, wantBytes: 16_384},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			budget := agenteval.Budget{MaxOutputTokens: test.runTokens}
			if got := evaluationConversationOutputTokens(budget); got != test.wantTokens {
				t.Fatalf("output tokens = %d, want %d", got, test.wantTokens)
			}
			if got := evaluationConversationOutputBytes(budget); got != test.wantBytes {
				t.Fatalf("output bytes = %d, want %d", got, test.wantBytes)
			}
		})
	}
}
