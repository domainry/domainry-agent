package application

import (
	"context"
	"errors"
)

var (
	errConversationRunCancelled        = errors.New("conversation run cancelled")
	errConversationDelegationCancelled = errors.New("conversation delegation cancelled")
	errConversationRunLeaseLost        = errors.New("conversation run lease lost")
	errConversationRunInterrupted      = errors.New("conversation run interrupted")
)

func conversationCancellationCode(ctx context.Context) string {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errConversationRunCancelled):
		return "run_cancelled"
	case errors.Is(cause, errConversationDelegationCancelled):
		return "delegation_cancelled"
	case errors.Is(cause, errConversationRunLeaseLost):
		return "lease_lost"
	case errors.Is(cause, errConversationRunInterrupted):
		return "run_interrupted"
	case errors.Is(cause, context.DeadlineExceeded):
		return "execution_timeout"
	default:
		return "execution_interrupted"
	}
}
