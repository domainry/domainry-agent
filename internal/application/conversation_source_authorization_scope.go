package application

import (
	"context"
	"sync/atomic"
)

type conversationSourceEvaluationKey struct {
	dependencies conversationContextUseCasesDependencies
}
type conversationSourceEvaluation struct {
	id     uint64
	closed atomic.Bool
}

var conversationSourceEvaluationSequence atomic.Uint64
var conversationInputAdmissionSequence atomic.Uint64

func (s *conversationContextUseCases) sourceEvaluationID(ctx context.Context) uint64 {
	if boundary, _ := ctx.Value(conversationSourceEvaluationKey{s.conversationContextUseCasesDependencies}).(*conversationSourceEvaluation); boundary != nil {
		return boundary.id
	}
	return 0
}

func (s *conversationContextUseCases) beginSourceAuthorizationEvaluation(ctx context.Context) (context.Context, func() error) {
	if current, _ := ctx.Value(conversationSourceEvaluationKey{s.conversationContextUseCasesDependencies}).(*conversationSourceEvaluation); current != nil && !current.closed.Load() {
		return ctx, func() error { return nil }
	}
	if s.options.BeginSourceAuthorizationScope == nil {
		return ctx, func() error { return nil }
	}
	ctx, finish := s.options.BeginSourceAuthorizationScope(ctx)
	boundary := &conversationSourceEvaluation{id: conversationSourceEvaluationSequence.Add(1)}
	return context.WithValue(ctx, conversationSourceEvaluationKey{s.conversationContextUseCasesDependencies}, boundary), func() error {
		if !boundary.closed.CompareAndSwap(false, true) {
			return nil
		}
		return finish()
	}
}
