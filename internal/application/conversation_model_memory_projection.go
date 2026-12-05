package application

import (
	"context"
	"fmt"

	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// conversationModelProjectionCompiler composes the independent Memory and
// delegated work-budget projectors at the Effect lifecycle boundary. Each
// child compiles the complete prepared/outcome collection; no child performs
// per-Effect I/O.
type conversationModelProjectionCompiler struct {
	memory     enterpriseconversation.ModelMemoryProjectionScope
	workBudget *enterpriseconversation.WorkBudgetProjectionScope
}

func (compiler conversationModelProjectionCompiler) CompileStartEffects(ctx context.Context, prepared []harness.PreparedEffect) (execution.DecisionParticipants, error) {
	out, err := compiler.compileMemoryStart(prepared)
	if err != nil {
		return execution.DecisionParticipants{}, err
	}
	if compiler.workBudget == nil {
		return out, nil
	}
	budget, err := (conversationModelWorkBudgetCompiler{scope: *compiler.workBudget}).CompileStartEffects(ctx, prepared)
	if err != nil {
		return execution.DecisionParticipants{}, err
	}
	return appendConversationModelParticipants(out, budget), nil
}

func (compiler conversationModelProjectionCompiler) CompileSettleEffects(ctx context.Context, prepared []harness.PreparedEffect, outcomes []harnessports.EffectExecutionOutcome, settlements []harness.EffectSettlement) (execution.DecisionParticipants, error) {
	out, err := compiler.compileMemorySettle(prepared, outcomes, settlements)
	if err != nil {
		return execution.DecisionParticipants{}, err
	}
	if compiler.workBudget == nil {
		return out, nil
	}
	budget, err := (conversationModelWorkBudgetCompiler{scope: *compiler.workBudget}).CompileSettleEffects(ctx, prepared, outcomes, settlements)
	if err != nil {
		return execution.DecisionParticipants{}, err
	}
	return appendConversationModelParticipants(out, budget), nil
}

func (compiler conversationModelProjectionCompiler) compileMemoryStart(prepared []harness.PreparedEffect) (execution.DecisionParticipants, error) {
	projection, enabled, err := enterpriseconversation.CompileModelMemoryStartProjection(compiler.memory, prepared)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation model-Memory start projection: %w", err)
	}
	if !enabled {
		return execution.DecisionParticipants{}, nil
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.ModelMemoryStartProjectionContract, 1, projection)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("freeze Conversation model-Memory start projection: %w", err)
	}
	return execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterpriseconversation.ModelMemoryProjectionHandlerKey, IdempotencyKey: projection.Scope.RunID + ":model-memory:start:" + string(payload.Digest()), Payload: payload,
	}}}, nil
}

func (compiler conversationModelProjectionCompiler) compileMemorySettle(prepared []harness.PreparedEffect, outcomes []harnessports.EffectExecutionOutcome, settlements []harness.EffectSettlement) (execution.DecisionParticipants, error) {
	projection, enabled, err := enterpriseconversation.CompileModelMemorySettleProjection(compiler.memory, prepared, outcomes, settlements)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("compile Conversation model-Memory settle projection: %w", err)
	}
	if !enabled {
		return execution.DecisionParticipants{}, nil
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.ModelMemorySettleProjectionContract, 1, projection)
	if err != nil {
		return execution.DecisionParticipants{}, fmt.Errorf("freeze Conversation model-Memory settle projection: %w", err)
	}
	return execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterpriseconversation.ModelMemoryProjectionHandlerKey, IdempotencyKey: projection.Scope.RunID + ":model-memory:settle:" + string(payload.Digest()), Payload: payload,
	}}}, nil
}

func appendConversationModelParticipants(left, right execution.DecisionParticipants) execution.DecisionParticipants {
	left.Events = append(left.Events, right.Events...)
	left.Projections = append(left.Projections, right.Projections...)
	left.Outbox = append(left.Outbox, right.Outbox...)
	return left
}

var _ execution.EffectParticipantCompiler = conversationModelProjectionCompiler{}
