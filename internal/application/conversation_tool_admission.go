package application

import (
	"bytes"
	"errors"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

var errConversationToolExecutionLimit = errors.New("Conversation Tool execution limit reached")

// conversationToolAdmissionPolicy owns the mutable, run-scoped admission
// state for model-declared Tool collections. AdmitBatch is atomic: it computes
// the complete next state first and publishes it only when every call fits.
// Invalid JSON is fingerprinted as raw bytes and left to the Tool argument
// rejection path, which records a durable failed receipt without executing it.
type conversationToolAdmissionPolicy struct {
	budget       agentharness.BudgetPolicy
	used         agentharness.BudgetUsage
	topLevelUsed int
	seen         map[string]int
}

func newConversationToolAdmissionPolicy(maxToolCalls int) (*conversationToolAdmissionPolicy, error) {
	budget, err := agentharness.NewToolBudgetPolicy(int64(maxToolCalls), agentharness.UnlimitedBudget)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation tool budget: %w", err)
	}
	return &conversationToolAdmissionPolicy{budget: budget, seen: make(map[string]int)}, nil
}

func (policy *conversationToolAdmissionPolicy) AdmitBatch(calls []agentsdk.ConversationToolCall) error {
	if policy == nil || len(calls) == 0 {
		return fmt.Errorf("admit Conversation Tool collection: invalid empty collection")
	}
	nextSeen := make(map[string]int, len(policy.seen)+len(calls))
	for fingerprint, count := range policy.seen {
		nextSeen[fingerprint] = count
	}
	for _, call := range calls {
		fingerprint := conversationToolCallFingerprint(call)
		nextSeen[fingerprint]++
		if nextSeen[fingerprint] > 3 {
			return fmt.Errorf("%w: repeated call fingerprint", errConversationToolExecutionLimit)
		}
	}
	charge, err := agentharness.NewToolBudgetUsage(int64(len(calls)), 0)
	if err != nil {
		return fmt.Errorf("compile Conversation tool collection charge: %w", err)
	}
	next, err := policy.budget.Reserve(policy.used, charge)
	if err != nil {
		if errors.Is(err, agentharness.ErrBudgetExceeded) {
			return fmt.Errorf("%w: %v", errConversationToolExecutionLimit, err)
		}
		return fmt.Errorf("reserve Conversation tool collection budget: %w", err)
	}
	policy.used = next
	policy.topLevelUsed += len(calls)
	policy.seen = nextSeen
	return nil
}

func (policy *conversationToolAdmissionPolicy) TopLevelUsed() int {
	if policy == nil {
		return 0
	}
	return policy.topLevelUsed
}

func (policy *conversationToolAdmissionPolicy) ObserveTotal(total int) error {
	if policy == nil || total < policy.topLevelUsed {
		return fmt.Errorf("record Conversation tool usage: invalid total %d", total)
	}
	used, err := agentharness.NewToolBudgetUsage(int64(total), 0)
	if err != nil {
		return fmt.Errorf("record Conversation tool usage: %w", err)
	}
	if _, err = policy.budget.Reserve(agentharness.BudgetUsage{}, used); err != nil {
		if errors.Is(err, agentharness.ErrBudgetExceeded) {
			return fmt.Errorf("%w: %v", errConversationToolExecutionLimit, err)
		}
		return fmt.Errorf("validate Conversation tool usage: %w", err)
	}
	policy.used = used
	return nil
}

func conversationToolCallFingerprint(call agentsdk.ConversationToolCall) string {
	canonical, err := jsonschema.UnmarshalJSON(bytes.NewReader([]byte(call.Arguments)))
	if err != nil {
		return mustConversationDigest([]any{call.Name, call.Arguments})
	}
	return mustConversationDigest([]any{call.Name, canonical})
}
