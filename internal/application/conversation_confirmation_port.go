package application

import (
	"context"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

type conversationConfirmationBatchVerifier interface {
	VerifyConversationToolConfirmations(context.Context, []sdk.ConversationToolRequest) ([]bool, []error, error)
}

// Offered only to startup tool composition. External adapters receive the
// public verification port, never Agent persistence or application objects.
type assemblyConfirmationHost struct {
	sdk.ConversationToolHost
	runtimeID string
	repo      persistence.ConversationRepository
	ports     *conversationRepositoryPorts
}

func (h *assemblyConfirmationHost) VerifyConversationToolConfirmation(ctx context.Context, r sdk.ConversationToolRequest) (bool, error) {
	if !r.Authority.Known || r.Authority.RuntimeID != h.runtimeID || r.Authority.TenantID == "" || r.Authority.UserID == "" || r.Definition.Effect != "write" || r.ConversationID == "" || r.RunID == "" || r.Call.ID == "" || r.Call.Name != r.Definition.Key || r.Confirmation == nil || r.ConfirmationID == "" {
		return false, nil
	}
	if r.OutcomeInspectionToken != "" {
		if inspector := h.ports.execution.outcomes; inspector != nil {
			return inspector.VerifyConversationOutcomeInspection(ctx, r)
		}
		return false, nil
	}
	repo := h.ports.execution.interactions
	if repo == nil {
		return false, conversationFailure("unavailable", "interaction_unavailable")
	}
	// Repository lookup checks current conversation ownership, the exact run
	// and call, and any approved list scope. Caller-supplied receipt fields are
	// compared to that durable record, never accepted on their own.
	if _, err := h.repo.Run(ctx, r.ConversationID, r.RunID, r.Authority); err != nil {
		return false, err
	}
	record, found, err := repo.ExecutionInteraction(ctx, personalToolClaim(r), r.Step, r.Call.ID, "confirmation")
	if err != nil || !found {
		return false, err
	}
	i := record.Interaction
	confirmed := confirmationReceipt(i, r.Authority)
	argumentsHash, err := conversationJSONStringDigest(r.Call.Arguments)
	if err != nil {
		return false, fmt.Errorf("hash Conversation Tool confirmation arguments: %w", err)
	}
	return confirmed != nil && mustConversationDigest(confirmed) == mustConversationDigest(r.Confirmation) && confirmed.ID == r.ConfirmationID && i.Tool == r.Definition.Key && i.ActionKey == r.Definition.ActionKey && i.ToolVersion == r.Definition.Version && i.DefinitionHash == conversationToolDefinitionDigest(r.Definition) && i.ArgumentsHash == argumentsHash, nil
}

func (h *assemblyConfirmationHost) VerifyConversationToolConfirmations(ctx context.Context, requests []sdk.ConversationToolRequest) ([]bool, []error, error) {
	repo := h.ports.execution.confirmationBatch
	if repo == nil {
		return nil, nil, conversationFailure("unavailable", "confirmation_batch_unavailable")
	}
	return repo.VerifyConversationToolConfirmations(ctx, requests)
}

type assemblyConfirmationBatchAuthorizingHost struct {
	*assemblyConfirmationHost
	authorizer enterpriseconversation.ToolBatchAuthorizer
}

func (h *assemblyConfirmationBatchAuthorizingHost) AuthorizeConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolAuthorization, []error, error) {
	return h.authorizer.AuthorizeConversationTools(ctx, requests)
}

type assemblyConfirmationBatchInvokingHost struct {
	*assemblyConfirmationBatchAuthorizingHost
	invoker enterpriseconversation.ToolBatchInvoker
}

func (h *assemblyConfirmationBatchInvokingHost) InvokeConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolResult, []error, error) {
	return h.invoker.InvokeConversationTools(ctx, requests)
}

type assemblyConfirmationFullBatchHost struct {
	*assemblyConfirmationBatchInvokingHost
	reconciler enterpriseconversation.ToolBatchReconciler
}

func (h *assemblyConfirmationFullBatchHost) ReconcileConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolResult, []error, error) {
	return h.reconciler.ReconcileConversationTools(ctx, requests)
}

func newAssemblyConfirmationHost(host sdk.ConversationToolHost, runtimeID string, repo persistence.ConversationRepository, ports *conversationRepositoryPorts) sdk.ConversationToolHost {
	base := &assemblyConfirmationHost{ConversationToolHost: host, runtimeID: runtimeID, repo: repo, ports: ports}
	authorizer, authorizesBatch := host.(enterpriseconversation.ToolBatchAuthorizer)
	if !authorizesBatch {
		return base
	}
	authorizing := &assemblyConfirmationBatchAuthorizingHost{assemblyConfirmationHost: base, authorizer: authorizer}
	invoker, invokesBatch := host.(enterpriseconversation.ToolBatchInvoker)
	if !invokesBatch {
		return authorizing
	}
	invoking := &assemblyConfirmationBatchInvokingHost{assemblyConfirmationBatchAuthorizingHost: authorizing, invoker: invoker}
	reconciler, reconcilesBatch := host.(enterpriseconversation.ToolBatchReconciler)
	if !reconcilesBatch {
		return invoking
	}
	return &assemblyConfirmationFullBatchHost{assemblyConfirmationBatchInvokingHost: invoking, reconciler: reconciler}
}

var _ sdk.ConversationConfirmationVerifier = (*assemblyConfirmationHost)(nil)

// Composition must preserve the original host's optional result policy. In
// particular, an accepted local result can become unreadable after revocation.
func (h *assemblyConfirmationHost) AuthorizeConversationToolResult(ctx context.Context, r sdk.ConversationToolRequest, out sdk.ConversationToolResult) error {
	if p, ok := h.ConversationToolHost.(sdk.ConversationToolResultAuthorizer); ok {
		return p.AuthorizeConversationToolResult(ctx, r, out)
	}
	auth, err := h.AuthorizeConversationTool(ctx, r)
	if err != nil {
		return err
	}
	if !auth.Granted {
		return conversationFailure("forbidden", "tool_access_denied")
	}
	return nil
}

func (h *assemblyConfirmationHost) AuthorizeConversationInteraction(ctx context.Context, a sdk.ConversationAuthority, in sdk.ConversationInteraction) (sdk.ConversationToolAuthorization, error) {
	if p, ok := h.ConversationToolHost.(sdk.ConversationInteractionAuthorizer); ok {
		return p.AuthorizeConversationInteraction(ctx, a, in)
	}
	return sdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "interaction_unavailable")
}
