package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var ErrCodingEffectInvalid = errors.New("conversation Coding Effect invalid")

type codingEffectToolHost struct {
	definition agentsdk.ConversationToolDefinition
	authorizer agentsdk.ConversationToolAuthorizer
	runtime    agentsdk.ConversationCodingRuntime
}

// NewCodingEffectHandler adapts a Runtime-owned Coding capability to the same
// durable Tool Effect lifecycle without routing through the product ToolHost.
func NewCodingEffectHandler(definition agentsdk.ConversationToolDefinition, authorizer agentsdk.ConversationToolAuthorizer, runtime agentsdk.ConversationCodingRuntime) (harnessports.EffectHandler, error) {
	handlers, err := NewCodingEffectHandlers([]agentsdk.ConversationToolDefinition{definition}, authorizer, runtime)
	if err != nil || len(handlers) != 1 {
		return nil, errors.Join(ErrCodingEffectInvalid, err)
	}
	return handlers[0], nil
}

func CompileCodingEffectHandlers(definitions []agentsdk.ConversationToolDefinition, authorizer agentsdk.ConversationToolAuthorizer, runtime agentsdk.ConversationCodingRuntime) []ToolEffectHandlerCompilation {
	registrations := make([]toolEffectHandlerRegistration, len(definitions))
	known := make([]bool, len(definitions))
	for index, definition := range definitions {
		known[index] = knownCodingDefinition(definition)
		host := &codingEffectToolHost{definition: cloneToolDefinition(definition), authorizer: authorizer, runtime: runtime}
		registrations[index] = toolEffectHandlerRegistration{
			definition: definition, authorizer: authorizer, host: host,
			resourcePool: harness.EffectResourcePoolCode, filesystem: harness.EffectFilesystemScoped, network: harness.EffectNetworkNone,
		}
	}
	results := compileToolEffectHandlerBatch(registrations)
	for index := range results {
		if !known[index] || runtime == nil {
			results[index].Handler = nil
			results[index].Err = fmt.Errorf("coding_handlers[%d].%s: %w", index, definitions[index].Key, ErrCodingEffectInvalid)
		}
	}
	return results
}

func NewCodingEffectHandlers(definitions []agentsdk.ConversationToolDefinition, authorizer agentsdk.ConversationToolAuthorizer, runtime agentsdk.ConversationCodingRuntime) ([]harnessports.EffectHandler, error) {
	results := CompileCodingEffectHandlers(definitions, authorizer, runtime)
	handlers := make([]harnessports.EffectHandler, 0, len(results))
	diagnostics := make([]error, 0)
	for _, result := range results {
		if result.Err != nil {
			diagnostics = append(diagnostics, result.Err)
			continue
		}
		handlers = append(handlers, result.Handler)
	}
	if len(diagnostics) != 0 {
		return nil, errors.Join(append([]error{ErrCodingEffectInvalid}, diagnostics...)...)
	}
	return handlers, nil
}

func knownCodingDefinition(definition agentsdk.ConversationToolDefinition) bool {
	for _, known := range agentsdk.ConversationCodingTools() {
		if known.Key == definition.Key && toolDefinitionDigest(known) == toolDefinitionDigest(definition) {
			return true
		}
	}
	return false
}

func (host *codingEffectToolHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{cloneToolDefinition(host.definition)}, nil
}

func (host *codingEffectToolHost) AuthorizeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return host.authorizer.AuthorizeConversationTool(ctx, request)
}

func (host *codingEffectToolHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.execute(ctx, request, false)
}

func (host *codingEffectToolHost) ReconcileConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.execute(ctx, request, true)
}

func (host *codingEffectToolHost) execute(ctx context.Context, request agentsdk.ConversationToolRequest, reconcile bool) (agentsdk.ConversationToolResult, error) {
	if host == nil || host.runtime == nil || request.Call.Name != host.definition.Key || toolDefinitionDigest(request.Definition) != toolDefinitionDigest(host.definition) {
		return agentsdk.ConversationToolResult{}, ErrCodingEffectInvalid
	}
	return host.runtime.ExecuteConversationCoding(ctx, agentsdk.ConversationCodingRequest{
		Scope: agentsdk.ConversationCodingScope{
			RuntimeID: strings.TrimSpace(request.Authority.RuntimeID), TenantID: strings.TrimSpace(request.Authority.TenantID),
			UserID: strings.TrimSpace(request.Authority.UserID), ConversationID: strings.TrimSpace(request.ConversationID), RunID: strings.TrimSpace(request.RunID),
		},
		Tool: request.Call.Name, Arguments: []byte(request.Call.Arguments), IdempotencyKey: request.IdempotencyKey, Reconcile: reconcile,
	})
}
