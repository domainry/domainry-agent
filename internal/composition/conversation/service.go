// Package conversation composes the generic Agent with optional local capabilities.
package conversation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/application"
)

func NewService(ctx context.Context, repo persistence.ConversationRepository, model sdk.ConversationModel, runtime string, options application.ConversationOptions) (*application.ConversationService, error) {
	service, err := NewServiceWithoutExecutionRuntime(ctx, repo, model, runtime, options)
	if err != nil {
		return nil, err
	}
	if model != nil {
		workers := options.Workers
		if workers == 0 {
			workers = 2
		}
		poll := options.Poll
		if poll == 0 {
			poll = time.Second
		}
		runRuntime, runtimeErr := application.NewRunExecutionRuntime(workers, max(poll, 100*time.Millisecond), application.NewConversationRunExecutionSource(service))
		if runtimeErr != nil {
			return nil, errors.Join(fmt.Errorf("assemble Conversation execution Runtime: %w", runtimeErr), service.Close())
		}
		if err = service.BindExecutionRuntime(runRuntime); err != nil {
			return nil, errors.Join(err, runRuntime.Close(), service.Close())
		}
		if err = runRuntime.Start(ctx); err != nil {
			return nil, errors.Join(fmt.Errorf("start Conversation execution: %w", err), service.Close())
		}
	}
	return service, nil
}

// NewServiceWithoutExecutionRuntime is used only by full Agent Assembly, which
// binds Conversation into the process-wide RunExecutionRuntime.
func NewServiceWithoutExecutionRuntime(ctx context.Context, repo persistence.ConversationRepository, model sdk.ConversationModel, runtime string, options application.ConversationOptions) (*application.ConversationService, error) {
	service, err := application.NewConversationService(ctx, repo, model, runtime, options)
	if err != nil {
		return nil, err
	}
	digest := service.ConversationRepositoryCapabilityDigest()
	if digest == "" {
		return nil, errors.Join(fmt.Errorf("Conversation repository capability digest is unavailable"), service.Close())
	}
	slog.InfoContext(ctx, "compiled Conversation repository capabilities", "digest", digest)
	specDigest := service.HarnessSpecDigest()
	if specDigest == "" {
		return nil, errors.Join(fmt.Errorf("Conversation HarnessSpec digest is unavailable"), service.Close())
	}
	slog.InfoContext(ctx, "compiled immutable Conversation HarnessSpec", "digest", specDigest)
	return service, nil
}
