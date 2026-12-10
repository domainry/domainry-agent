package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

type conversationHistoryBatchFailureProbe struct {
	persistence.ConversationRepository
	err error
}

func (r *conversationHistoryBatchFailureProbe) ExecutionHistory(context.Context, persistence.ConversationClaim, int) ([]persistence.ConversationExecutionStep, []persistence.ConversationToolExecution, []int, error) {
	return nil, nil, nil, r.err
}

type conversationSingleExecutionReadProbe struct {
	persistence.ConversationRepository
	persistence.ConversationExecutionRepository
	stepCalls int
	toolCalls int
}

func (r *conversationSingleExecutionReadProbe) ExecutionStep(context.Context, persistence.ConversationClaim, int, *agentsdk.ConversationStepRequest) (persistence.ConversationExecutionStep, bool, error) {
	r.stepCalls++
	return persistence.ConversationExecutionStep{}, false, nil
}

func (r *conversationSingleExecutionReadProbe) ExecutionTools(context.Context, persistence.ConversationClaim, int) ([]persistence.ConversationToolExecution, error) {
	r.toolCalls++
	return nil, nil
}

func TestExecutionHistoryRejectsMissingBatchCapabilityWithoutSingleReads(t *testing.T) {
	repo := &conversationSingleExecutionReadProbe{}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo}})
	_, _, _, err := service.executionHistory(t.Context(), persistence.ConversationClaim{}, 100)
	if err == nil || !strings.Contains(err.Error(), "history batch repository is unavailable") {
		t.Fatalf("missing batch error=%v", err)
	}
	if repo.stepCalls != 0 || repo.toolCalls != 0 {
		t.Fatalf("single reads were used: steps=%d tools=%d", repo.stepCalls, repo.toolCalls)
	}
	ports := compileConversationRepositoryPortsForTest(repo)
	if ports.execution.execution == nil || ports.execution.history != nil {
		t.Fatalf("focused test adapter did not preserve missing history capability: %+v", ports.execution)
	}
}

func TestExecutionHistoryPreservesBatchFailureCause(t *testing.T) {
	want := errors.New("database unavailable")
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: &conversationHistoryBatchFailureProbe{err: want}}})
	_, _, _, err := service.executionHistory(t.Context(), persistence.ConversationClaim{}, 1)
	if !errors.Is(err, want) || !strings.Contains(err.Error(), "read conversation execution history batch") {
		t.Fatalf("batch failure error=%v", err)
	}
}
