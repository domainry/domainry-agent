package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
)

const (
	conversationToolInputTypeIdentity  = "github.com/domainry/domainry-agent-sdk.ConversationToolDefinition.InputSchema"
	conversationToolOutputTypeIdentity = "github.com/domainry/domainry-agent-sdk.ConversationToolDefinition.OutputSchema"
)

func conversationToolDefinitionDigest(definition agentsdk.ConversationToolDefinition) string {
	digest, err := enterpriseconversation.ToolDefinitionDigest(definition)
	if err != nil {
		return ""
	}
	return string(digest)
}

func sameConversationToolDefinition(left, right agentsdk.ConversationToolDefinition) bool {
	leftDigest := conversationToolDefinitionDigest(left)
	rightDigest := conversationToolDefinitionDigest(right)
	if leftDigest != "" || rightDigest != "" {
		return leftDigest != "" && leftDigest == rightDigest
	}
	// Incomplete definitions are never executable registrations, but narrow
	// source-policy fixtures and validation paths may still compare them. Keep
	// that fallback exact: only valid contracts receive canonical JSON semantics.
	return mustConversationDigest(left) == mustConversationDigest(right)
}

type conversationCatalogCacheEntry struct {
	compiled map[string]conversationCompiledTool
}
type conversationCatalogEvaluationKey struct {
	dependencies conversationContextUseCasesDependencies
}
type conversationCatalogEvaluation struct {
	mu       sync.Mutex
	closed   bool
	catalogs map[string][]byte
}

func (s *conversationContextUseCases) compiledConversationTools(definitions []agentsdk.ConversationToolDefinition) (map[string]conversationCompiledTool, error) {
	raw, err := json.Marshal(definitions)
	if err != nil {
		return nil, err
	}
	_, compiled, err := s.compileCatalogSnapshot(raw)
	return compiled, err
}

// Reuse applies only to a synchronous discovery/catalog operation, never a
// model wait, tool execution, task lease or another HTTP request.
func (s *conversationContextUseCases) beginCatalogEvaluation(ctx context.Context) (context.Context, func()) {
	key := conversationCatalogEvaluationKey{s.conversationContextUseCasesDependencies}
	if current, _ := ctx.Value(key).(*conversationCatalogEvaluation); current != nil {
		current.mu.Lock()
		active := !current.closed
		current.mu.Unlock()
		if active {
			return ctx, func() {}
		}
	}
	endOwner := func() {}
	if s.options.BeginToolCatalogScope != nil {
		ctx, endOwner = s.options.BeginToolCatalogScope(ctx)
	}
	memo := &conversationCatalogEvaluation{catalogs: make(map[string][]byte)}
	return context.WithValue(ctx, key, memo), func() {
		memo.mu.Lock()
		memo.closed, memo.catalogs = true, nil
		memo.mu.Unlock()
		endOwner()
	}
}

func (s *conversationContextUseCases) compileCatalogSnapshot(raw []byte) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error) {
	var definitions []agentsdk.ConversationToolDefinition
	if err := json.Unmarshal(raw, &definitions); err != nil {
		return nil, nil, err
	}
	key, err := conversationCatalogContractKey(s.toolProtocols, definitions)
	if err != nil {
		return nil, nil, errors.Join(conversationFailure("unavailable", "tool_catalog_invalid"), fmt.Errorf("compile Tool catalog identity: %w", err))
	}
	s.catalogCacheMu.Lock()
	defer s.catalogCacheMu.Unlock()
	entry, found := s.catalogCache[key]
	if !found {
		compiled, err := compileConversationTools(s.toolProtocols, definitions)
		if err != nil {
			return nil, nil, err
		}
		for key, tool := range compiled {
			if tool.input.HasOpaqueValues() && s.options.ToolArgumentValidator == nil {
				return nil, nil, errors.Join(conversationFailure("unavailable", "tool_catalog_invalid"), fmt.Errorf("Tool %q opaque input requires semantic validation", key))
			}
		}
		entry = conversationCatalogCacheEntry{compiled: compiled}
		if s.catalogCache == nil || len(s.catalogCache) >= 32 {
			s.catalogCache = make(map[string]conversationCatalogCacheEntry)
		}
		s.catalogCache[key] = entry
	}
	// Schema objects are immutable. Maps and definition bytes returned to a
	// caller are owned copies; availability filtering cannot poison the cache.
	compiled := make(map[string]conversationCompiledTool, len(definitions))
	for _, definition := range definitions {
		value := entry.compiled[definition.Key]
		value.definition = definition
		compiled[definition.Key] = value
	}
	return definitions, compiled, nil
}

type conversationToolContractCacheIdentity struct {
	Key, Version              string
	InputType, InputDigest    string
	OutputType, OutputDigest  string
	CanonicalDefinitionDigest string
}

func conversationCatalogContractKey(protocols *conversationToolProtocolRegistry, definitions []agentsdk.ConversationToolDefinition) (string, error) {
	identities := make([]conversationToolContractCacheIdentity, len(definitions))
	for index, definition := range definitions {
		inputSchema, err := conversationToolInputContractSchema(protocols, definition)
		if err != nil {
			return "", err
		}
		canonicalInput, inputDigest, err := execution.CanonicalJSONContract(inputSchema)
		if err != nil {
			return "", err
		}
		canonicalOutput, outputDigest, err := execution.CanonicalHandlerOutputJSONContract(definition.OutputSchema, definition.MaxOutputBytes)
		if err != nil {
			return "", err
		}
		canonicalDefinition := definition
		canonicalDefinition.InputSchema = canonicalInput
		canonicalDefinition.OutputSchema = canonicalOutput
		identities[index] = conversationToolContractCacheIdentity{
			Key: definition.Key, Version: definition.Version,
			InputType: conversationToolInputTypeIdentity, InputDigest: inputDigest,
			OutputType: conversationToolOutputTypeIdentity, OutputDigest: outputDigest,
			CanonicalDefinitionDigest: mustConversationDigest(canonicalDefinition),
		}
	}
	return mustConversationDigest(identities), nil
}

func (s *conversationContextUseCases) catalogEvaluationCache(ctx context.Context, a agentsdk.ConversationAuthority) (*conversationCatalogEvaluation, string) {
	memo, _ := ctx.Value(conversationCatalogEvaluationKey{s.conversationContextUseCasesDependencies}).(*conversationCatalogEvaluation)
	all, _ := ctx.Value(conversationAgentCatalogKey{}).(bool)
	key := mustConversationDigest([]any{a, selectedConversationAgent(ctx), all})
	return memo, key
}
