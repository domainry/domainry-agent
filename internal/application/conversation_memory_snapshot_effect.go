package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type conversationMemorySnapshotEffectHost struct {
	service conversationMemorySnapshotEffectDependencies
}

type conversationMemorySnapshotEffectDependencies interface {
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
	conversationMemorySnapshotRequest(context.Context, persistence.ConversationClaim, sdk.Conversation) (sdk.MemoryContextRequest, error)
	conversationRepository() persistence.ConversationRepository
	resolveConversationMemorySnapshot(context.Context, sdk.MemoryContextRequest, string, time.Time) (sdk.MemoryContextSnapshot, error)
}

func (host conversationMemorySnapshotEffectHost) AuthorizeConversationMemorySnapshotEffect(ctx context.Context, request enterpriseconversation.MemorySnapshotEffectRequest) (enterpriseconversation.MemorySnapshotEffectAuthorization, error) {
	service := host.service
	claim, ok := conversationEffectClaim(ctx)
	if service == nil || !ok || claim.Authority != request.Authority || claim.Run.ID != request.RunID || claim.Run.ConversationID != request.ConversationID || claim.Run.Attempt != request.RunAttempt || memoryAttemptID(claim.Run.ID, claim.Run.Attempt) != request.AttemptID {
		return enterpriseconversation.MemorySnapshotEffectAuthorization{}, conversationFailure("conflict", "run_changed")
	}
	if err := service.authorizeConversationClaim(ctx, claim, "memory"); err != nil {
		return enterpriseconversation.MemorySnapshotEffectAuthorization{}, err
	}
	conversation, err := service.conversationRepository().Get(ctx, claim.Run.ConversationID, claim.Authority)
	if err != nil {
		return enterpriseconversation.MemorySnapshotEffectAuthorization{}, fmt.Errorf("load Conversation Memory policy: %w", err)
	}
	if !conversation.MemoryEnabled {
		return enterpriseconversation.MemorySnapshotEffectAuthorization{Allowed: false, Reason: "memory_disabled"}, nil
	}
	current, err := service.conversationMemorySnapshotRequest(ctx, claim, conversation)
	if err != nil {
		return enterpriseconversation.MemorySnapshotEffectAuthorization{}, err
	}
	if mustConversationDigest(current) != mustConversationDigest(request.Context) {
		return enterpriseconversation.MemorySnapshotEffectAuthorization{}, conversationFailure("conflict", "memory_policy_changed")
	}
	return enterpriseconversation.MemorySnapshotEffectAuthorization{Allowed: true}, nil
}

func (host conversationMemorySnapshotEffectHost) ResolveConversationMemorySnapshot(ctx context.Context, request enterpriseconversation.MemorySnapshotEffectRequest) (sdk.MemoryContextSnapshot, error) {
	if host.service == nil {
		return sdk.MemoryContextSnapshot{}, conversationFailure("unavailable", "memory_provider_unavailable")
	}
	return host.service.resolveConversationMemorySnapshot(ctx, request.Context, request.AttemptID, time.UnixMilli(request.FrozenAt).UTC())
}

func (s *conversationContextUseCases) runConversationMemorySnapshotEffect(ctx context.Context, claim persistence.ConversationClaim, request sdk.MemoryContextRequest) (sdk.MemoryContextSnapshot, error) {
	if s == nil || s.effectRuntime == nil {
		return sdk.MemoryContextSnapshot{}, fmt.Errorf("Conversation Memory Snapshot Effect Runtime is unavailable")
	}
	session := conversationRunSession(ctx)
	if session == nil {
		return sdk.MemoryContextSnapshot{}, fmt.Errorf("Conversation Memory Snapshot Effect Run session is unavailable")
	}
	attemptID := memoryAttemptID(claim.Run.ID, claim.Run.Attempt)
	value := enterpriseconversation.MemorySnapshotEffectRequest{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
		RunAttempt: claim.Run.Attempt, AttemptID: attemptID, FrozenAt: time.Now().UTC().UnixMilli(), Context: request,
	}
	effectID := agentharness.EffectID("memory_snapshot_" + mustConversationDigest([]any{claim.Run.ID, claim.Run.Attempt, attemptID}))
	effect, err := enterpriseconversation.NewMemorySnapshotEffectRequest(effectID, "conversation-memory-snapshot:"+attemptID, value)
	if err != nil {
		return sdk.MemoryContextSnapshot{}, fmt.Errorf("compile Conversation Memory Snapshot Effect: %w", err)
	}
	for _, snapshot := range session.State().Effects() {
		if snapshot.ID() != effectID {
			continue
		}
		committed := snapshot.Request()
		stored, decodeErr := enterpriseconversation.DecodeMemorySnapshotEffectRequest(committed)
		if decodeErr != nil || stored.Authority != claim.Authority || stored.ConversationID != claim.Run.ConversationID || stored.RunID != claim.Run.ID || stored.RunAttempt != claim.Run.Attempt || stored.AttemptID != attemptID {
			return sdk.MemoryContextSnapshot{}, errors.Join(fmt.Errorf("restore Conversation Memory Snapshot Effect %q", effectID), decodeErr)
		}
		effect = committed
		break
	}
	effectCtx := withConversationEffectClaim(ctx, claim)
	run, err := s.effectRuntime.RunBatch(effectCtx, session, []agentharness.EffectRequest{effect}, execution.EffectDecisionParticipants{})
	if errors.Is(err, execution.ErrEffectAlreadySettled) {
		return decodeSettledConversationMemorySnapshotEffect(session.State(), effectID, attemptID)
	}
	if err != nil {
		return sdk.MemoryContextSnapshot{}, err
	}
	outcomes := run.ExecutionOutcomes()
	if len(outcomes) != 1 || outcomes[0].EffectID != effectID || outcomes[0].Index != 0 {
		return sdk.MemoryContextSnapshot{}, fmt.Errorf("Conversation Memory Snapshot Effect outcome mapping is invalid")
	}
	if outcomes[0].Err != nil {
		return sdk.MemoryContextSnapshot{}, outcomes[0].Err
	}
	return enterpriseconversation.DecodeMemorySnapshotEffectResult(outcomes[0].Result, attemptID)
}

func decodeSettledConversationMemorySnapshotEffect(state agentharness.State, effectID agentharness.EffectID, attemptID string) (sdk.MemoryContextSnapshot, error) {
	for _, effect := range state.Effects() {
		if effect.ID() != effectID {
			continue
		}
		if effect.Receipt() == nil {
			if failure := effect.Failure(); failure != nil {
				return sdk.MemoryContextSnapshot{}, fmt.Errorf("Conversation Memory Snapshot Effect %q settled as %s: %s", effectID, effect.State(), failure.Code())
			}
			return sdk.MemoryContextSnapshot{}, fmt.Errorf("Conversation Memory Snapshot Effect %q settled without a receipt", effectID)
		}
		result, err := harnessports.NewEffectResultFromReceipt(*effect.Receipt())
		if err != nil {
			return sdk.MemoryContextSnapshot{}, fmt.Errorf("restore Conversation Memory Snapshot Effect receipt: %w", err)
		}
		return enterpriseconversation.DecodeMemorySnapshotEffectResult(result, attemptID)
	}
	return sdk.MemoryContextSnapshot{}, fmt.Errorf("settled Conversation Memory Snapshot Effect %q is missing", effectID)
}

var _ enterpriseconversation.MemorySnapshotEffectHost = conversationMemorySnapshotEffectHost{}
