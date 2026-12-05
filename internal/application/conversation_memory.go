package application

import (
	"context"
	"fmt"
	"strings"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/observability"
)

const (
	conversationMemoryContextItems = 8
	conversationMemoryContextBytes = 4096
)

func normalizeConversationMemory(memory sdk.ConversationMemory) sdk.ConversationMemory {
	return enterprisememory.Normalize(memory)
}

func normalizeMemoryTopics(values []string) []string {
	return enterprisememory.NormalizeTopics(values)
}

func memoryApplicable(memory sdk.ConversationMemory, projectID, conversationID, taskID string) bool {
	switch memory.Scope.Kind {
	case sdk.ConversationMemoryScopeTenant:
		return true
	case sdk.ConversationMemoryScopeProject:
		return projectID != "" && memory.Scope.ProjectID == projectID
	case sdk.ConversationMemoryScopeConversation:
		return conversationID != "" && memory.Scope.ConversationID == conversationID
	case sdk.ConversationMemoryScopeTask:
		return taskID != "" && memory.Scope.TaskID == taskID
	}
	return false
}

func memoryLiteralMatch(memory sdk.ConversationMemory, query string) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return true
	}
	parts := []string{memory.Title, memory.Content, memory.Kind, memory.Scope.Kind, memory.Uncertainty}
	parts = append(parts, memory.AppliesTo...)
	return strings.Contains(strings.ToLower(strings.Join(parts, "\n")), query)
}

func (s *conversationContextUseCases) conversationMemorySnapshot(ctx context.Context, claim persistence.ConversationClaim, conversation sdk.Conversation) (out sdk.MemoryContextSnapshot, returnErr error) {
	ctx, retrievalSpan := observability.StartRetrieval(ctx, "agent.conversation.memory.retrieve", claim.Run.ID, claim.Run.Attempt)
	defer func() {
		code := ""
		if returnErr != nil {
			code = conversationModelFailureCode(returnErr, "memory_retrieval_failed")
		}
		observability.Finish(retrievalSpan, "", code, returnErr)
	}()
	request, err := s.conversationMemorySnapshotRequest(ctx, claim, conversation)
	if err != nil {
		return sdk.MemoryContextSnapshot{}, err
	}
	snapshot, err := s.runConversationMemorySnapshotEffect(ctx, claim, request)
	if err != nil {
		return sdk.MemoryContextSnapshot{}, fmt.Errorf("resolve Conversation Memory Effect: %w", err)
	}
	return snapshot, nil
}

func (s *conversationContextUseCases) conversationMemorySnapshotRequest(ctx context.Context, claim persistence.ConversationClaim, conversation sdk.Conversation) (sdk.MemoryContextRequest, error) {
	query := ""
	if claim.Run.UserSeq > 0 {
		messages, historyErr := s.repo.History(ctx, claim.Run.ConversationID, claim.Run.UserSeq-1, claim.Run.UserSeq, 1, claim.Authority)
		if historyErr != nil {
			return sdk.MemoryContextRequest{}, historyErr
		}
		if len(messages) == 1 {
			query = messages[0].Content
		}
	}
	taskID := ""
	if claim.Run.BackgroundTask != nil {
		taskID = claim.Run.BackgroundTask.TaskID
	}
	policy := sdk.AgentMemoryPolicy{
		ContractVersion: sdk.AgentMemoryPolicyVersion, Enabled: true, ReferenceSaved: true, ReferenceHistory: true,
		RetrievalMode: sdk.AgentMemoryRetrievalHybrid,
		CandidateMode: sdk.AgentMemoryCandidateDisabled, MaxItems: conversationMemoryContextItems, MaxBytes: conversationMemoryContextBytes,
	}
	external := conversationExternalMemoryProviders(s.options)
	if len(external) != 0 {
		policy.ProviderKeys = []string{"*"}
	}
	request := sdk.MemoryContextRequest{
		Consumer: sdk.AgentMemoryConsumerConversation, RuntimeID: claim.Authority.RuntimeID, TenantID: claim.Authority.TenantID, UserID: claim.Authority.UserID, RoleKey: claim.Authority.RoleKey,
		ProjectID: conversation.MemoryPreference.ProjectID, ConversationID: claim.Run.ConversationID, TaskID: taskID, RunID: claim.Run.ID,
		Query: query, Policy: policy, Preference: conversation.MemoryPreference,
	}
	return effectiveMemoryContextRequest(request), nil
}

func (s *conversationContextUseCases) resolveConversationMemorySnapshot(ctx context.Context, request sdk.MemoryContextRequest, attemptID string, frozenAt time.Time) (sdk.MemoryContextSnapshot, error) {
	repository := s.repositoryCapabilities().content.memory
	if repository == nil {
		return sdk.MemoryContextSnapshot{}, conversationFailure("unavailable", "memory_provider_persistence_unavailable")
	}
	providers, err := enterprisememory.NewDefaultProviders(repository, s.options.MemoryRanker, execution.WallClock{})
	if err != nil {
		return sdk.MemoryContextSnapshot{}, fmt.Errorf("assemble Enterprise Memory Providers: %w", err)
	}
	providers = append(providers, conversationExternalMemoryProviders(s.options)...)
	snapshot, err := resolveMemorySnapshotWithHarness(ctx, request, attemptID, providers, s.options.MemoryRanker, frozenAt)
	if err != nil {
		return sdk.MemoryContextSnapshot{}, fmt.Errorf("resolve Conversation Memory pipeline: %w", err)
	}
	return snapshot, nil
}

func conversationExternalMemoryProviders(options ConversationOptions) []sdk.MemoryContextProvider {
	providers := make([]sdk.MemoryContextProvider, 0, len(options.MemoryProviders)+1)
	appendProvider := func(provider sdk.MemoryContextProvider) {
		if provider == nil {
			return
		}
		providers = append(providers, provider)
	}
	for _, provider := range options.MemoryProviders {
		appendProvider(provider)
	}
	appendProvider(options.MemoryProvider)
	return providers
}

func memorySourceProjection(source *sdk.ConversationMemorySource) *sdk.ConversationMemorySource {
	if source == nil {
		return nil
	}
	out := *source
	return &out
}

func memoryContextProjection(items []sdk.ConversationMemory) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, memory := range items {
		out = append(out, map[string]any{
			"id": memory.ID, "kind": memory.Kind, "title": memory.Title, "content": memory.Content,
			"scope": memory.Scope, "applies_to": memory.AppliesTo, "source": memorySourceProjection(memory.Source),
			"correction": memory.Correction, "uncertainty": memory.Uncertainty, "updated_at": memory.UpdatedAt,
			"status": memory.Status, "importance": memory.Importance, "confidence": memory.Confidence,
			"valid_from": memory.ValidFrom, "valid_until": memory.ValidUntil, "last_verified_at": memory.LastVerifiedAt,
		})
	}
	return out
}

func memorySnapshotProjection(snapshot sdk.MemoryContextSnapshot) map[string]any {
	items := make([]map[string]any, 0, len(snapshot.Items))
	for _, item := range snapshot.Items {
		items = append(items, memoryPromptProjection(item))
	}
	return map[string]any{"snapshot_id": snapshot.ID, "content_hash": snapshot.ContentHash, "items": items}
}
