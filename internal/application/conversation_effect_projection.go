package application

import (
	"context"
	"errors"
	"fmt"

	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type conversationEffectProjectionCompiler struct {
	scope       enterpriseconversation.ToolProjectionScope
	coordinates map[harness.EffectID]conversationToolEffectCoordinate
}

type conversationToolEffectCoordinate struct {
	parentCallID  string
	dispatchIndex int
}

func (compiler conversationEffectProjectionCompiler) CompileStartEffects(_ context.Context, prepared []harness.PreparedEffect) (execution.DecisionParticipants, error) {
	projection, err := enterpriseconversation.CompileToolStartProjection(compiler.scope, prepared)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation Tool start projection: %w", err)
	}
	for index := range projection.Items {
		coordinate, found := compiler.coordinates[projection.Items[index].EffectID]
		if !found {
			continue
		}
		projection.Items[index].ParentCallID = coordinate.parentCallID
		projection.Items[index].DispatchIndex = coordinate.dispatchIndex
	}
	if !projection.Valid() {
		return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation Tool start projection coordinates: projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.ToolStartProjectionContract, 1, projection)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("freeze Conversation Tool start projection: %w", err)
	}
	return execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterpriseconversation.ToolProjectionHandlerKey, IdempotencyKey: compiler.scope.RunID + ":tools:start:" + string(payload.Digest()), Payload: payload,
	}}}, nil
}

func (compiler conversationEffectProjectionCompiler) CompileSettleEffects(_ context.Context, prepared []harness.PreparedEffect, outcomes []harnessports.EffectExecutionOutcome, settlements []harness.EffectSettlement) (execution.DecisionParticipants, error) {
	projection, err := enterpriseconversation.CompileToolSettleProjection(compiler.scope, prepared, outcomes, settlements)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation Tool settle projection: %w", err)
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.ToolSettleProjectionContract, 1, projection)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("freeze Conversation Tool settle projection: %w", err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterpriseconversation.ToolProjectionHandlerKey, IdempotencyKey: compiler.scope.RunID + ":tools:settle:" + string(payload.Digest()), Payload: payload,
	}}}
	for index, item := range projection.Items {
		if item.Result.Status != "uncertain" {
			continue
		}
		waitProjection := enterpriseconversation.InteractionWaitProjection{
			Scope: enterpriseconversation.InteractionProjectionScope{
				Authority: compiler.scope.Authority, ConversationID: compiler.scope.ConversationID, RunID: compiler.scope.RunID,
				LeaseOwner: compiler.scope.LeaseOwner, Fence: compiler.scope.Fence,
			},
			Step: compiler.scope.Step, CallID: item.CallID, Kind: "reconciliation",
			Question: "外部操作的结果尚未确认。继续时将查询实际结果，已完成的操作不会重新执行。",
		}
		var deferred *conversationInteractionWaitError
		if errors.As(outcomes[index].Err, &deferred) {
			waitProjection = deferred.projection
		}
		waitMutation, waitErr := conversationInteractionWaitMutation(waitProjection)
		if waitErr != nil {
			return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation reconciliation projection: %w", waitErr)
		}
		participants.Projections = append(participants.Projections, waitMutation)
		break
	}
	return participants, nil
}

var _ execution.EffectParticipantCompiler = conversationEffectProjectionCompiler{}
