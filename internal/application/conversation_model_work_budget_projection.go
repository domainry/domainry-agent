package application

import (
	"context"
	"fmt"

	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// conversationModelWorkBudgetCompiler converts only already-prepared and
// already-settled Model Effect facts into synchronous persistence mutations.
// It performs no Store or Provider I/O; the registered projector runs inside
// the same Harness commit transaction as the Effect state and receipt.
type conversationModelWorkBudgetCompiler struct {
	scope enterpriseconversation.WorkBudgetProjectionScope
}

func (compiler conversationModelWorkBudgetCompiler) CompileStartEffects(_ context.Context, prepared []harness.PreparedEffect) (execution.DecisionParticipants, error) {
	projection, enabled, err := enterpriseconversation.CompileWorkBudgetStartProjection(compiler.scope, prepared)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation work-budget start projection: %w", err)
	}
	if !enabled {
		return execution.DecisionParticipants{}, nil
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.WorkBudgetStartProjectionContract, 1, projection)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("freeze Conversation work-budget start projection: %w", err)
	}
	return execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey:     enterpriseconversation.WorkBudgetProjectionHandlerKey,
		IdempotencyKey: projection.Scope.RunID + ":work-budget:start:" + string(payload.Digest()),
		Payload:        payload,
	}}}, nil
}

func (compiler conversationModelWorkBudgetCompiler) CompileSettleEffects(_ context.Context, prepared []harness.PreparedEffect, outcomes []harnessports.EffectExecutionOutcome, settlements []harness.EffectSettlement) (execution.DecisionParticipants, error) {
	projection, enabled, err := enterpriseconversation.CompileWorkBudgetSettleProjection(compiler.scope, prepared, outcomes, settlements)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation work-budget settlement projection: %w", err)
	}
	if !enabled {
		return execution.DecisionParticipants{}, nil
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.WorkBudgetSettleProjectionContract, 1, projection)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("freeze Conversation work-budget settlement projection: %w", err)
	}
	return execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey:     enterpriseconversation.WorkBudgetProjectionHandlerKey,
		IdempotencyKey: projection.Scope.RunID + ":work-budget:settle:" + string(payload.Digest()),
		Payload:        payload,
	}}}, nil
}

var _ execution.EffectParticipantCompiler = conversationModelWorkBudgetCompiler{}
