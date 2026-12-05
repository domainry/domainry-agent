package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

// ConversationContextLineageQuery addresses one immutable model-input
// revision. Step -1 is the reply ModelInput; non-negative steps are execution
// inputs. InputRevision is explicit so invalidation can create a new immutable
// input without overwriting the lineage admitted for an earlier request.
type ConversationContextLineageQuery struct {
	Authority      agentsdk.ConversationAuthority
	ConversationID string
	RunID          string
	Step           int
	InputRevision  int64
}

// ConversationContextLineageResult preserves query order and isolates corrupt
// or missing items. MessageIndexes aligns with Bundle.Fragments().
type ConversationContextLineageResult struct {
	Query          ConversationContextLineageQuery
	Bundle         *agentharness.ContextBundle
	MessageIndexes []int
	Err            error
}

// ConversationContextLineageBatchReader loads a set of input DAGs in two
// physical reads (fragments and parent edges). Implementations must not loop
// over a single-input repository method.
type ConversationContextLineageBatchReader interface {
	ConversationContextLineages(context.Context, []ConversationContextLineageQuery) ([]ConversationContextLineageResult, error)
}
