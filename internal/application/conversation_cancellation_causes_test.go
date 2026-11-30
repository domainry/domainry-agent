package application

import (
	"context"
	"testing"
)

func TestConversationCancellationCodePreservesExecutionCause(t *testing.T) {
	tests := []struct {
		name  string
		cause error
		want  string
	}{
		{name: "run", cause: errConversationRunCancelled, want: "run_cancelled"},
		{name: "delegation", cause: errConversationDelegationCancelled, want: "delegation_cancelled"},
		{name: "lease", cause: errConversationRunLeaseLost, want: "lease_lost"},
		{name: "remote interruption", cause: errConversationRunInterrupted, want: "run_interrupted"},
		{name: "timeout", cause: context.DeadlineExceeded, want: "execution_timeout"},
		{name: "generic", cause: context.Canceled, want: "execution_interrupted"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(test.cause)
			if got := conversationCancellationCode(ctx); got != test.want {
				t.Fatalf("code=%q want=%q cause=%v", got, test.want, context.Cause(ctx))
			}
		})
	}
}
