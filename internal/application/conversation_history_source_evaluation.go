package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

type conversationInputInvalidationRepository interface {
	InvalidateConversationInput(context.Context, persistence.ConversationClaim, int, int64, string) (bool, error)
}

type conversationInputAdmissionRepository interface {
	AdmitConversationInput(context.Context, persistence.ConversationClaim, int, int64, string) (bool, error)
}

func (s *conversationContextUseCases) conversationInputAuthorizationEpoch(ctx context.Context, claim persistence.ConversationClaim, step int) (string, error) {
	raw, err := json.Marshal(struct {
		Protocol string `json:"protocol"`
		Runtime  string `json:"runtime"`
		Boundary uint64 `json:"boundary,omitempty"`
		Receipt  uint64 `json:"receipt"`
		RunID    string `json:"run_id"`
		Attempt  int    `json:"attempt"`
		Step     int    `json:"step"`
		Revision int64  `json:"revision"`
	}{
		Protocol: "conversation-context-admission-v1",
		Runtime:  s.owner,
		Boundary: s.sourceEvaluationID(ctx),
		Receipt:  conversationInputAdmissionSequence.Add(1),
		RunID:    claim.Run.ID,
		Attempt:  claim.Run.Attempt,
		Step:     step,
		Revision: 1,
	})
	if err != nil {
		return "", fmt.Errorf("encode Conversation input authorization epoch: %w", err)
	}
	return string(agentharness.NewDigest(raw)), nil
}

func (s *conversationContextUseCases) admitConversationInput(ctx context.Context, claim persistence.ConversationClaim, step int, epoch string) error {
	repository := s.repositoryCapabilities().execution.inputAdmission
	if repository == nil {
		return nil
	}
	if _, err := repository.AdmitConversationInput(ctx, claim, step, 1, epoch); err != nil {
		return fmt.Errorf("persist Conversation input admission: %w", err)
	}
	return nil
}

func conversationInputInvalidationCode(err error) (string, bool) {
	var failure *sdk.Error
	if !errors.As(err, &failure) || failure.Class != "forbidden" {
		return "", false
	}
	code := strings.TrimPrefix(strings.TrimSpace(failure.Code), "agent.conversation.")
	if !conversationKey(code) {
		code = "source_access_denied"
	}
	return code, true
}

func (s *conversationContextUseCases) invalidateConversationInputAfterRevocation(ctx context.Context, claim persistence.ConversationClaim, step int, err error) error {
	code, revoked := conversationInputInvalidationCode(err)
	if !revoked {
		return err
	}
	repository := s.repositoryCapabilities().execution.inputInvalidation
	if repository == nil {
		return err
	}
	if _, invalidateErr := repository.InvalidateConversationInput(ctx, claim, step, 1, code); invalidateErr != nil {
		return errors.Join(err, invalidateErr)
	}
	return err
}

// modelHistorySources validates every assistant message's transitive source
// graph against current authority before its text can enter a new model input.
// The immutable message remains stored for audit even when validation fails.
func (s *conversationContextUseCases) modelHistorySources(ctx context.Context, history []sdk.ConversationMessage, authority sdk.ConversationAuthority, consumerConversationID string) (roots [][]sdk.ConversationRunReference, err error) {
	ctx, finish := s.beginSourceAuthorizationEvaluation(ctx)
	defer func() {
		if checkErr := finish(); checkErr != nil {
			roots, err = nil, errors.Join(err, fmt.Errorf("finish history source authorization evaluation: %w", checkErr))
		}
	}()
	audit := s.sourceAudit(authority, consumerConversationID)
	roots = make([][]sdk.ConversationRunReference, len(history))
	frontier := make([]sdk.ConversationRunReference, 0, min(len(history), 256))
	seen := make(map[sdk.ConversationRunReference]bool, min(len(history), 256))
	for _, message := range history {
		if message.Role != "assistant" || message.RunID == "" {
			continue
		}
		ref := sdk.ConversationRunReference{ConversationID: message.ConversationID, RunID: message.RunID}
		if !seen[ref] {
			seen[ref] = true
			frontier = append(frontier, ref)
		}
	}
	if len(frontier) > 256 {
		return nil, conversationFailure("unavailable", "source_limit_exceeded")
	}
	if err := audit.preloadGraph(ctx, frontier); err != nil {
		return nil, err
	}
	for i, message := range history {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if message.Role != "assistant" || message.RunID == "" {
			continue
		}
		reference := sdk.ConversationRunReference{ConversationID: message.ConversationID, RunID: message.RunID}
		if _, err := audit.run(ctx, reference); err != nil {
			return nil, err
		}
		// Persist the direct immutable locator. Reauthorization of this locator
		// recursively evaluates the same transitive graph on every later boundary.
		roots[i] = []sdk.ConversationRunReference{reference}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return roots, nil
}

// authorizeConversationModelInput is the final revocation barrier immediately
// before a Model Effect. It is intentionally rerun for every retry/attempt.
func (s *conversationContextUseCases) authorizeConversationModelInput(ctx context.Context, claim persistence.ConversationClaim, input sdk.ConversationModelRequest) (err error) {
	return evaluateConversationModelInputAuthorization(s, ctx, claim, input, true)
}

// validateConversationModelInput performs the Effect-prepare authorization
// check without claiming that Provider I/O has been released. The Effect
// handler freezes the returned Identity revision and reruns the admitting
// check immediately before Invoke, closing the revocation window without
// writing two input-admission facts for one Provider attempt.
func validateConversationModelInput(s *conversationContextUseCases, ctx context.Context, claim persistence.ConversationClaim, input sdk.ConversationModelRequest) error {
	return evaluateConversationModelInputAuthorization(s, ctx, claim, input, false)
}

func evaluateConversationModelInputAuthorization(s *conversationContextUseCases, ctx context.Context, claim persistence.ConversationClaim, input sdk.ConversationModelRequest, persistAdmission bool) (err error) {
	ctx, finish := s.beginSourceAuthorizationEvaluation(ctx)
	epoch, epochErr := s.conversationInputAuthorizationEpoch(ctx, claim, -1)
	if epochErr != nil {
		return epochErr
	}
	defer func() {
		if checkErr := finish(); checkErr != nil {
			err = errors.Join(err, fmt.Errorf("finish model input source authorization evaluation: %w", checkErr))
		}
		if err == nil {
			err = s.admitConversationModelContext(input, epoch, time.Now().UTC().UnixMilli())
		}
		if err == nil && persistAdmission && input.Purpose == "reply" {
			err = s.admitConversationInput(ctx, claim, -1, epoch)
		}
		if err != nil && input.Purpose == "reply" {
			err = s.invalidateConversationInputAfterRevocation(ctx, claim, -1, err)
		}
	}()
	if input.Sources != nil {
		if _, err = s.sourceAudit(claim.Authority, claim.Run.ConversationID).sources(ctx, input.Sources); err != nil {
			return err
		}
	}
	if err = s.reauthorizeConversationMemoryContext(ctx, claim, input.MemoryContext); err != nil {
		return err
	}
	if input.Context != nil {
		messages, stepErr := conversationStepMessages(input)
		if stepErr != nil {
			return stepErr
		}
		if err = s.reauthorizeConversationContextSources(ctx, claim, input.Context, messages, "reply", 0); err != nil {
			return err
		}
	}
	return nil
}
