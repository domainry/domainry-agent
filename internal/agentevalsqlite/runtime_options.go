package agentevalsqlite

import (
	"time"

	"github.com/domainry/domainry-agent/internal/agenteval"
)

// evaluationConversationLease matches the production default. The previous
// sub-second lease forced PostgreSQL heartbeats into the same write window as
// streamed model deltas and could fence a healthy live Provider call.
const evaluationConversationLease = 30 * time.Second

const (
	evaluationConversationContextBytes  = 512 * 1024
	evaluationConversationMaxInputBytes = 32 * 1024
	evaluationConversationSummaryBytes  = 8 * 1024
)

// evaluationConversationProviderMaxOutputTokens is a per-model-call limit.
// agenteval.Budget.MaxOutputTokens is deliberately a cumulative run budget:
// retries and multi-step workflows may spend it across several Provider calls.
const evaluationConversationProviderMaxOutputTokens int64 = 8_000

func evaluationConversationOutputTokens(budget agenteval.Budget) int {
	tokens := budget.MaxOutputTokens
	if tokens < 0 {
		return 0
	}
	if tokens > evaluationConversationProviderMaxOutputTokens {
		tokens = evaluationConversationProviderMaxOutputTokens
	}
	return int(tokens)
}

func evaluationConversationOutputBytes(budget agenteval.Budget) int {
	return evaluationConversationOutputTokens(budget) * 4
}
