package application

import (
	"context"
	"fmt"
	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/definition"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"slices"
	"time"
)

func (s *conversationAgentUseCases) configureProfile() error {
	if s.options.AssembleTools != nil && s.options.ToolHost != nil {
		original := s.options.ToolHost
		h, err := s.options.AssembleTools(newAssemblyConfirmationHost(original, s.runtimeID, s.repo, s.repositoryCapabilities()))
		if err != nil {
			return err
		}
		s.options.ToolHost = newExtensionInteractionHost(h, original)
	}
	if s.options.Agent == nil {
		return nil
	}
	available := append(agentPersonalConversationTools(), sdk.ArtifactConversationTools()...)
	if s.options.CodeRuntime == nil || s.options.CodingRuntime == nil {
		available = slices.DeleteFunc(available, func(definition sdk.ConversationToolDefinition) bool {
			return s.options.CodeRuntime == nil && definition.Key == sdk.ConversationCodeToolKey || s.options.CodingRuntime == nil && sdk.IsConversationCodingTool(definition.Key)
		})
	}
	available = append(available, s.options.ToolDefinitions...)
	keys := []string{}
	for _, d := range available {
		keys = append(keys, d.Key)
	}
	p, err := definition.CompileProfile(*s.options.Agent, s.options.Skills, keys)
	if err != nil {
		return err
	}
	// Copy trusted configuration; mutations by the caller cannot change a live Agent.
	s.profile = &p
	if s.options.ToolHost != nil {
		allowed := map[string]bool{}
		for _, k := range p.Tools {
			allowed[k] = true
		}
		s.options.ToolHost = newProfileToolHost(s.options.ToolHost, allowed)
	}
	l := p.Limits
	if l.TimeoutSeconds > 0 {
		s.options.RunTimeout = min(s.options.RunTimeout, time.Duration(l.TimeoutSeconds)*time.Second)
	}
	if l.MaxSteps > 0 {
		s.options.MaxSteps = min(s.options.MaxSteps, l.MaxSteps)
	}
	if l.MaxToolCalls > 0 {
		s.options.MaxToolCalls = min(s.options.MaxToolCalls, l.MaxToolCalls)
	}
	if l.MaxInputBytes > 0 {
		s.options.MaxInputBytes = min(s.options.MaxInputBytes, l.MaxInputBytes)
	}
	if l.MaxOutputBytes > 0 {
		s.options.MaxOutputBytes = min(s.options.MaxOutputBytes, l.MaxOutputBytes)
	}
	return nil
}

type profileToolHost struct {
	base    sdk.ConversationToolHost
	allowed map[string]bool
}

type profileBatchAuthorizingHost struct {
	*profileToolHost
	authorizer enterpriseconversation.ToolBatchAuthorizer
}

func (h *profileBatchAuthorizingHost) AuthorizeConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolAuthorization, []error, error) {
	for _, request := range requests {
		if !conversationProfileAllows(ctx, request.Definition.Key, h.allowed) {
			return make([]sdk.ConversationToolAuthorization, len(requests)), make([]error, len(requests)), nil
		}
	}
	return h.authorizer.AuthorizeConversationTools(ctx, requests)
}

type profileBatchInvokingHost struct {
	*profileBatchAuthorizingHost
	invoker enterpriseconversation.ToolBatchInvoker
}

func (h *profileBatchInvokingHost) InvokeConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolResult, []error, error) {
	for _, request := range requests {
		if !conversationProfileAllows(ctx, request.Definition.Key, h.allowed) {
			return nil, nil, fmt.Errorf("tool is not loaded by this Agent")
		}
	}
	return h.invoker.InvokeConversationTools(ctx, requests)
}

type profileFullBatchHost struct {
	*profileBatchInvokingHost
	reconciler enterpriseconversation.ToolBatchReconciler
}

func (h *profileFullBatchHost) ReconcileConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolResult, []error, error) {
	for _, request := range requests {
		if !conversationProfileAllows(ctx, request.Definition.Key, h.allowed) {
			return nil, nil, fmt.Errorf("tool is not loaded by this Agent")
		}
	}
	return h.reconciler.ReconcileConversationTools(ctx, requests)
}

func newProfileToolHost(base sdk.ConversationToolHost, allowed map[string]bool) sdk.ConversationToolHost {
	profile := &profileToolHost{base: base, allowed: allowed}
	authorizer, authorizesBatch := base.(enterpriseconversation.ToolBatchAuthorizer)
	if !authorizesBatch {
		return profile
	}
	authorizing := &profileBatchAuthorizingHost{profileToolHost: profile, authorizer: authorizer}
	invoker, invokesBatch := base.(enterpriseconversation.ToolBatchInvoker)
	if !invokesBatch {
		return authorizing
	}
	invoking := &profileBatchInvokingHost{profileBatchAuthorizingHost: authorizing, invoker: invoker}
	reconciler, reconcilesBatch := base.(enterpriseconversation.ToolBatchReconciler)
	if !reconcilesBatch {
		return invoking
	}
	return &profileFullBatchHost{profileBatchInvokingHost: invoking, reconciler: reconciler}
}

func (h *profileToolHost) ConversationTools(ctx context.Context, a sdk.ConversationAuthority) ([]sdk.ConversationToolDefinition, error) {
	defs, err := h.base.ConversationTools(ctx, a)
	out := []sdk.ConversationToolDefinition{}
	for _, d := range defs {
		if conversationProfileAllows(ctx, d.Key, h.allowed) {
			out = append(out, d)
		}
	}
	return out, err
}
func (h *profileToolHost) AuthorizeConversationTool(ctx context.Context, in sdk.ConversationToolRequest) (sdk.ConversationToolAuthorization, error) {
	if !conversationProfileAllows(ctx, in.Definition.Key, h.allowed) {
		return sdk.ConversationToolAuthorization{}, nil
	}
	return h.base.AuthorizeConversationTool(ctx, in)
}
func (h *profileToolHost) InvokeConversationTool(ctx context.Context, in sdk.ConversationToolRequest) (sdk.ConversationToolResult, error) {
	if !conversationProfileAllows(ctx, in.Definition.Key, h.allowed) {
		return sdk.ConversationToolResult{}, fmt.Errorf("tool is not loaded by this Agent")
	}
	return h.base.InvokeConversationTool(ctx, in)
}
func (h *profileToolHost) ReconcileConversationTool(ctx context.Context, in sdk.ConversationToolRequest) (sdk.ConversationToolResult, error) {
	if !conversationProfileAllows(ctx, in.Definition.Key, h.allowed) {
		return sdk.ConversationToolResult{}, fmt.Errorf("tool is not loaded by this Agent")
	}
	return h.base.ReconcileConversationTool(ctx, in)
}
func (h *profileToolHost) AuthorizeConversationToolResult(ctx context.Context, in sdk.ConversationToolRequest, out sdk.ConversationToolResult) error {
	if !conversationProfileAllows(ctx, in.Definition.Key, h.allowed) {
		return conversationFailure("forbidden", "tool_access_denied")
	}
	if p, ok := h.base.(sdk.ConversationToolResultAuthorizer); ok {
		return p.AuthorizeConversationToolResult(ctx, in, out)
	}
	return nil
}
func (h *profileToolHost) AuthorizeConversationInteraction(ctx context.Context, a sdk.ConversationAuthority, in sdk.ConversationInteraction) (sdk.ConversationToolAuthorization, error) {
	if p, ok := h.base.(sdk.ConversationInteractionAuthorizer); ok {
		return p.AuthorizeConversationInteraction(ctx, a, in)
	}
	return sdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "interaction_unavailable")
}

type extensionInteractionHost struct {
	sdk.ConversationToolHost
	original sdk.ConversationToolHost
}

type extensionInteractionBatchAuthorizingHost struct {
	*extensionInteractionHost
	authorizer enterpriseconversation.ToolBatchAuthorizer
}

func (h *extensionInteractionBatchAuthorizingHost) AuthorizeConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolAuthorization, []error, error) {
	return h.authorizer.AuthorizeConversationTools(ctx, requests)
}

type extensionInteractionBatchInvokingHost struct {
	*extensionInteractionBatchAuthorizingHost
	invoker enterpriseconversation.ToolBatchInvoker
}

func (h *extensionInteractionBatchInvokingHost) InvokeConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolResult, []error, error) {
	return h.invoker.InvokeConversationTools(ctx, requests)
}

type extensionInteractionFullBatchHost struct {
	*extensionInteractionBatchInvokingHost
	reconciler enterpriseconversation.ToolBatchReconciler
}

func (h *extensionInteractionFullBatchHost) ReconcileConversationTools(ctx context.Context, requests []sdk.ConversationToolRequest) ([]sdk.ConversationToolResult, []error, error) {
	return h.reconciler.ReconcileConversationTools(ctx, requests)
}

func newExtensionInteractionHost(host, original sdk.ConversationToolHost) sdk.ConversationToolHost {
	base := &extensionInteractionHost{ConversationToolHost: host, original: original}
	authorizer, authorizesBatch := host.(enterpriseconversation.ToolBatchAuthorizer)
	if !authorizesBatch {
		return base
	}
	authorizing := &extensionInteractionBatchAuthorizingHost{extensionInteractionHost: base, authorizer: authorizer}
	invoker, invokesBatch := host.(enterpriseconversation.ToolBatchInvoker)
	if !invokesBatch {
		return authorizing
	}
	invoking := &extensionInteractionBatchInvokingHost{extensionInteractionBatchAuthorizingHost: authorizing, invoker: invoker}
	reconciler, reconcilesBatch := host.(enterpriseconversation.ToolBatchReconciler)
	if !reconcilesBatch {
		return invoking
	}
	return &extensionInteractionFullBatchHost{extensionInteractionBatchInvokingHost: invoking, reconciler: reconciler}
}

func (h *extensionInteractionHost) AuthorizeConversationInteraction(ctx context.Context, a sdk.ConversationAuthority, in sdk.ConversationInteraction) (sdk.ConversationToolAuthorization, error) {
	if p, ok := h.original.(sdk.ConversationInteractionAuthorizer); ok {
		return p.AuthorizeConversationInteraction(ctx, a, in)
	}
	return sdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "interaction_unavailable")
}
func (h *extensionInteractionHost) AuthorizeConversationToolResult(ctx context.Context, in sdk.ConversationToolRequest, out sdk.ConversationToolResult) error {
	if p, ok := h.ConversationToolHost.(sdk.ConversationToolResultAuthorizer); ok {
		return p.AuthorizeConversationToolResult(ctx, in, out)
	}
	return nil
}
