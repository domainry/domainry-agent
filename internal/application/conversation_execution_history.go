package application

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/domainry/domainry-agent-sdk/persistence"
)

// Cohesive optional owner port: a native store verifies one current lease and
// reads the bounded run history in one transaction, rather than N transactions
// per step plus N queries per tool. No authorization decisions are cached.
type conversationExecutionHistoryRepository interface {
	ExecutionHistory(context.Context, persistence.ConversationClaim, int) ([]persistence.ConversationExecutionStep, []persistence.ConversationToolExecution, []int, error)
}

func (s *conversationExecutionUseCases) executionHistory(ctx context.Context, claim persistence.ConversationClaim, before int) (map[int]persistence.ConversationExecutionStep, map[int][]persistence.ConversationToolExecution, map[int]bool, error) {
	steps := map[int]persistence.ConversationExecutionStep{}
	tools := map[int][]persistence.ConversationToolExecution{}
	terminalSteps := map[int]bool{}
	if before == 0 {
		return steps, tools, terminalSteps, nil
	}
	repo := s.repositoryCapabilities().execution.history
	if repo == nil {
		return nil, nil, nil, errors.New("conversation execution history batch repository is unavailable")
	}
	values, records, terminals, err := repo.ExecutionHistory(ctx, claim, before)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read conversation execution history batch: %w", err)
	}
	for _, value := range values {
		if _, duplicate := steps[value.Number]; duplicate || value.Number < 0 || value.Number >= before {
			return nil, nil, nil, conversationFailure("conflict", "tool_result_invalid")
		}
		steps[value.Number] = value
	}
	for _, record := range records {
		if record.Step < 0 || record.Step >= before {
			return nil, nil, nil, conversationFailure("conflict", "tool_result_invalid")
		}
		tools[record.Step] = append(tools[record.Step], record)
	}
	for _, number := range terminals {
		if terminalSteps[number] || number < 0 || number >= before {
			return nil, nil, nil, conversationFailure("conflict", "tool_result_invalid")
		}
		terminalSteps[number] = true
	}
	return steps, tools, terminalSteps, nil
}

func executionHistoryChildren(records []persistence.ConversationToolExecution, parent string) []persistence.ConversationToolExecution {
	children := []persistence.ConversationToolExecution{}
	for _, record := range records {
		if record.ParentCallID == parent {
			children = append(children, record)
		}
	}
	sort.Slice(children, func(i, j int) bool { return children[i].DispatchIndex < children[j].DispatchIndex })
	return children
}
