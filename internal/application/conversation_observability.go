package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/observability"
)

// conversationModelTraceContext exposes only compaction counts and byte
// totals. The compacted content itself remains outside telemetry.
func conversationModelTraceContext(ctx context.Context, compaction *agentsdk.ConversationContextCompaction) (context.Context, error) {
	if compaction == nil {
		return ctx, nil
	}
	traceCtx, err := observability.WithContextCompaction(ctx, compaction.BeforeBytes, compaction.AfterBytes)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation context compaction trace facts: %w", err)
	}
	return traceCtx, nil
}
