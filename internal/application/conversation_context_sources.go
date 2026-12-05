package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

const conversationContextSourceLimit = 32

type registeredConversationContextSource struct {
	definition agentsdk.ConversationContextSourceDefinition
	source     agentsdk.ConversationContextSource
}

func (s registeredConversationContextSource) ConversationContextSourceDefinition() agentsdk.ConversationContextSourceDefinition {
	return s.definition
}

func (s registeredConversationContextSource) ReadConversationContext(ctx context.Context, request agentsdk.ConversationContextSourceRequest) (agentsdk.ConversationContextSourceContent, error) {
	return s.source.ReadConversationContext(ctx, request)
}

func (s registeredConversationContextSource) AuthorizeConversationContext(ctx context.Context, request agentsdk.ConversationContextSourceRequest, reference agentsdk.ConversationContextSourceReference) error {
	return s.source.AuthorizeConversationContext(ctx, request, reference)
}

func (s registeredConversationContextSource) IncludeConversationContext(request agentsdk.ConversationContextSourceRequest) bool {
	selector, ok := s.source.(agentsdk.ConversationContextSourceSelector)
	return !ok || selector.IncludeConversationContext(request)
}

func validConversationContextSourceKind(value string) bool {
	switch value {
	case agentsdk.ConversationContextKindProjectInstructions, agentsdk.ConversationContextKindBusinessRecord, agentsdk.ConversationContextKindFileReference, agentsdk.ConversationContextKindHostData:
		return true
	}
	return false
}

func validConversationContextSourceScope(value string) bool {
	switch value {
	case agentsdk.ConversationContextScopeTenant, agentsdk.ConversationContextScopeConversation, agentsdk.ConversationContextScopeTask:
		return true
	}
	return false
}

func validConversationContextSourceRefresh(value string) bool {
	return value == agentsdk.ConversationContextRefreshRun || value == agentsdk.ConversationContextRefreshStep
}

func validConversationContextSourceTrust(value string) bool {
	return value == agentsdk.ConversationContextTrustInstruction || value == agentsdk.ConversationContextTrustData || value == agentsdk.ConversationContextTrustReference
}

func prepareConversationContextSources(options *ConversationOptions) error {
	if len(options.ContextSources) > conversationContextSourceLimit {
		return fmt.Errorf("too many conversation context sources")
	}
	seen := make(map[string]int, len(options.ContextSources))
	diagnostics := make([]error, 0)
	total := 0
	registered := make([]agentsdk.ConversationContextSource, 0, len(options.ContextSources))
	for index, source := range options.ContextSources {
		path := fmt.Sprintf("context_sources[%d]", index)
		if source == nil {
			diagnostics = append(diagnostics, fmt.Errorf("%s: source is nil", path))
			continue
		}
		definition := source.ConversationContextSourceDefinition()
		path += "." + definition.Key
		if first, duplicate := seen[definition.Key]; duplicate {
			diagnostics = append(diagnostics, fmt.Errorf("%s: duplicate key first declared at context_sources[%d]", path, first))
			continue
		}
		seen[definition.Key] = index
		if !conversationKey(definition.Key) || !validConversationContextSourceKind(definition.Kind) || !validConversationContextSourceScope(definition.Scope) || !validConversationContextSourceRefresh(definition.Refresh) || !validConversationContextSourceTrust(definition.Trust) || definition.Order < -1000 || definition.Order > 1000 || definition.MaxBytes < 256 || definition.MaxBytes > 64*1024 {
			diagnostics = append(diagnostics, fmt.Errorf("%s: invalid kind/scope/refresh/trust/order/budget", path))
			continue
		}
		if definition.Trust == agentsdk.ConversationContextTrustInstruction && definition.Kind != agentsdk.ConversationContextKindProjectInstructions || definition.Kind == agentsdk.ConversationContextKindFileReference && definition.Trust != agentsdk.ConversationContextTrustReference || definition.StablePrefix && (definition.Trust != agentsdk.ConversationContextTrustInstruction || definition.Refresh != agentsdk.ConversationContextRefreshRun) {
			diagnostics = append(diagnostics, fmt.Errorf("%s: invalid trust relationship", path))
			continue
		}
		total += definition.MaxBytes
		registered = append(registered, registeredConversationContextSource{definition: definition, source: source})
	}
	if total > options.ContextBytes/2 {
		diagnostics = append(diagnostics, fmt.Errorf("context_sources: budget exceeds half the context budget"))
	}
	sort.Slice(registered, func(i, j int) bool {
		a, b := registered[i].ConversationContextSourceDefinition(), registered[j].ConversationContextSourceDefinition()
		if a.StablePrefix != b.StablePrefix {
			return a.StablePrefix
		}
		if a.Order != b.Order {
			return a.Order < b.Order
		}
		return a.Key < b.Key
	})
	if len(registered) > 1 && options.ContextSourceBatcher == nil {
		diagnostics = append(diagnostics, fmt.Errorf("context_sources: multiple sources require a collection batcher"))
	}
	if len(diagnostics) != 0 {
		return errors.Join(diagnostics...)
	}
	options.ContextSources = registered
	return nil
}

func (s *conversationContextUseCases) conversationContextSourceRequest(ctx context.Context, claim persistence.ConversationClaim, purpose string, step int) (agentsdk.ConversationContextSourceRequest, error) {
	history, err := s.repo.History(ctx, claim.Run.ConversationID, claim.Run.UserSeq-1, claim.Run.UserSeq, 1, claim.Authority)
	if err != nil {
		return agentsdk.ConversationContextSourceRequest{}, err
	}
	if len(history) != 1 || history[0].Seq != claim.Run.UserSeq || history[0].Role != "user" {
		return agentsdk.ConversationContextSourceRequest{}, conversationFailure("unavailable", "context_source_input_invalid")
	}
	request := agentsdk.ConversationContextSourceRequest{Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Purpose: purpose, Step: step, CurrentInput: history[0].Content, References: cloneConversationReferences(history[0].References)}
	if claim.Run.BackgroundTask != nil {
		request.TaskID = claim.Run.BackgroundTask.TaskID
	}
	return request, nil
}

type conversationContextFragmentPayload struct {
	Key       string                              `json:"key"`
	Kind      string                              `json:"kind"`
	Scope     string                              `json:"scope"`
	Version   string                              `json:"version"`
	UpdatedAt time.Time                           `json:"updated_at"`
	Content   any                                 `json:"content"`
	Sources   []agentsdk.ConversationRunReference `json:"sources,omitempty"`
}

func conversationContextSourceMessage(definition agentsdk.ConversationContextSourceDefinition, content agentsdk.ConversationContextSourceContent, request agentsdk.ConversationContextSourceRequest) (string, error) {
	contentValue := any(content.Content)
	// The interactive request source is code-owned JSON. Embed only that known
	// source structurally; generic source content remains an opaque string so a
	// JSON-looking business value cannot be reinterpreted by the Harness.
	if raw := json.RawMessage(content.Content); definition.Key == interactiveConversationRequestSourceKey && json.Valid(raw) {
		contentValue = raw
	}
	payload := conversationContextFragmentPayload{Key: definition.Key, Kind: definition.Kind, Scope: definition.Scope, Version: content.Version, UpdatedAt: content.UpdatedAt.UTC(), Content: contentValue, Sources: append([]agentsdk.ConversationRunReference(nil), content.Sources...)}
	payloadRaw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode conversation context source %q: %w", definition.Key, err)
	}
	scopeParts := []string{request.Authority.RuntimeID, request.Authority.TenantID, request.Authority.UserID, definition.Scope}
	switch definition.Scope {
	case agentsdk.ConversationContextScopeConversation:
		scopeParts = append(scopeParts, request.ConversationID)
	case agentsdk.ConversationContextScopeTask:
		scopeParts = append(scopeParts, request.ConversationID, request.TaskID)
	case agentsdk.ConversationContextScopeTenant:
	default:
		return "", fmt.Errorf("compile conversation context source %q: invalid scope %q", definition.Key, definition.Scope)
	}
	scopeDigest, err := agentharness.ContextScopeDigest(scopeParts...)
	if err != nil {
		return "", fmt.Errorf("compile conversation context source %q scope: %w", definition.Key, err)
	}
	kind, trust, origin := agentharness.ContextKindData, agentharness.ContextTrustUntrustedData, agentharness.ContextOriginExternalData
	switch definition.Trust {
	case agentsdk.ConversationContextTrustInstruction:
		kind, trust, origin = agentharness.ContextKindPolicy, agentharness.ContextTrustPolicyInstruction, agentharness.ContextOriginDeploymentPolicy
	case agentsdk.ConversationContextTrustReference:
		kind, trust, origin = agentharness.ContextKindReference, agentharness.ContextTrustOpaqueReference, agentharness.ContextOriginOpaqueReference
	case agentsdk.ConversationContextTrustData:
	default:
		return "", fmt.Errorf("compile conversation context source %q: invalid trust %q", definition.Key, definition.Trust)
	}
	originDigest := agentharness.NewDigest(payloadRaw)
	fragmentID := agentharness.FragmentID("context-" + string(originDigest)[:32])
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID: fragmentID, Kind: kind, Trust: trust, ScopeDigest: scopeDigest,
		Origin: agentharness.ContextOrigin{Class: origin, Locator: "registered-context:" + definition.Key, Revision: content.Version, Digest: originDigest},
	}, payload)
	if err != nil {
		return "", fmt.Errorf("compile conversation context source %q fragment: %w", definition.Key, err)
	}
	raw, err := json.Marshal(fragment)
	if err != nil {
		return "", fmt.Errorf("encode conversation context source %q fragment: %w", definition.Key, err)
	}
	return string(raw), nil
}

func applicableConversationContextSources(sources []agentsdk.ConversationContextSource, request agentsdk.ConversationContextSourceRequest) []agentsdk.ConversationContextSource {
	out := make([]agentsdk.ConversationContextSource, 0, len(sources))
	for _, source := range sources {
		definition := source.ConversationContextSourceDefinition()
		if definition.Scope == agentsdk.ConversationContextScopeTask && request.TaskID == "" {
			continue
		}
		if selector, ok := source.(agentsdk.ConversationContextSourceSelector); ok && !selector.IncludeConversationContext(request) {
			continue
		}
		out = append(out, source)
	}
	return out
}

func compileConversationContextSource(claim persistence.ConversationClaim, definition agentsdk.ConversationContextSourceDefinition, content agentsdk.ConversationContextSourceContent, request agentsdk.ConversationContextSourceRequest) (agentsdk.ConversationStepMessage, agentsdk.ConversationContextSourceReference, error) {
	if strings.TrimSpace(content.Version) == "" || len(content.Version) > 256 || content.UpdatedAt.IsZero() || !conversationText(content.Content, definition.MaxBytes, true) || len(content.Sources) > 64 {
		return agentsdk.ConversationStepMessage{}, agentsdk.ConversationContextSourceReference{}, conversationFailure("unavailable", "context_source_invalid")
	}
	for _, reference := range content.Sources {
		if reference.ConversationID == claim.Run.ConversationID && reference.RunID == claim.Run.ID {
			return agentsdk.ConversationStepMessage{}, agentsdk.ConversationContextSourceReference{}, conversationFailure("unavailable", "context_source_invalid")
		}
	}
	messageContent, err := conversationContextSourceMessage(definition, content, request)
	if err != nil {
		return agentsdk.ConversationStepMessage{}, agentsdk.ConversationContextSourceReference{}, err
	}
	role := "system"
	if definition.Trust != agentsdk.ConversationContextTrustInstruction {
		role = agentharness.ContextDataRole
	}
	message := agentsdk.ConversationStepMessage{Role: role, Content: messageContent, ContextSourceKey: definition.Key}
	reference := agentsdk.ConversationContextSourceReference{
		Key: definition.Key, Kind: definition.Kind, Scope: definition.Scope, Refresh: definition.Refresh, Trust: definition.Trust,
		Order: definition.Order, StablePrefix: definition.StablePrefix, DefinitionHash: mustConversationDigest(definition), Version: content.Version,
		ContentHash: mustConversationDigest(content.Content), MessageHash: mustConversationDigest(message.Content), UpdatedAt: content.UpdatedAt.UTC(), Sources: append([]agentsdk.ConversationRunReference(nil), content.Sources...),
	}
	return message, reference, nil
}

func contextSourceKeys(sources []agentsdk.ConversationContextSource) []string {
	keys := make([]string, len(sources))
	for index, source := range sources {
		keys[index] = source.ConversationContextSourceDefinition().Key
	}
	return keys
}

func contextSourceBatchErrors(operation string, keys []string, itemErrors []error, callErr error) error {
	joined := make([]error, 0, len(itemErrors)+1)
	if callErr != nil {
		joined = append(joined, fmt.Errorf("%s batch: %w", operation, callErr))
	}
	for index, itemErr := range itemErrors {
		if itemErr != nil {
			joined = append(joined, fmt.Errorf("%s context source %q: %w", operation, keys[index], itemErr))
		}
	}
	return errors.Join(joined...)
}

func (s *conversationContextUseCases) readConversationContextSources(ctx context.Context, claim persistence.ConversationClaim, sources []agentsdk.ConversationContextSource, request agentsdk.ConversationContextSourceRequest) ([]agentsdk.ConversationStepMessage, []agentsdk.ConversationContextSourceReference, error) {
	if len(sources) == 0 {
		return nil, nil, nil
	}
	keys := contextSourceKeys(sources)
	contents := make([]agentsdk.ConversationContextSourceContent, len(sources))
	if len(sources) == 1 {
		content, err := sources[0].ReadConversationContext(ctx, request)
		if err != nil {
			return nil, nil, fmt.Errorf("read context source %q: %w", keys[0], err)
		}
		contents[0] = content
	} else {
		if s.options.ContextSourceBatcher == nil {
			return nil, nil, fmt.Errorf("read registered context collection: batcher unavailable")
		}
		results, itemErrors, err := s.options.ContextSourceBatcher.ReadConversationContexts(ctx, request, keys)
		if len(results) != len(keys) || len(itemErrors) != len(keys) {
			return nil, nil, errors.Join(contextSourceBatchErrors("read", keys, normalizeContextSourceItemErrors(itemErrors, len(keys)), err), fmt.Errorf("registered context read batch returned %d results and %d errors for %d sources", len(results), len(itemErrors), len(keys)))
		}
		for index, result := range results {
			if result.Key != keys[index] {
				return nil, nil, errors.Join(contextSourceBatchErrors("read", keys, itemErrors, err), fmt.Errorf("registered context read batch identity mismatch at %d", index))
			}
			contents[index] = result.Content
		}
		if batchErr := contextSourceBatchErrors("read", keys, itemErrors, err); batchErr != nil {
			return nil, nil, batchErr
		}
	}
	messages := make([]agentsdk.ConversationStepMessage, len(sources))
	references := make([]agentsdk.ConversationContextSourceReference, len(sources))
	for index, source := range sources {
		message, reference, err := compileConversationContextSource(claim, source.ConversationContextSourceDefinition(), contents[index], request)
		if err != nil {
			return nil, nil, err
		}
		messages[index], references[index] = message, reference
	}
	return messages, references, nil
}

func normalizeContextSourceItemErrors(values []error, count int) []error {
	if len(values) == count {
		return values
	}
	return make([]error, count)
}

func (s *conversationContextUseCases) authorizeConversationContextReferences(ctx context.Context, sources []agentsdk.ConversationContextSource, request agentsdk.ConversationContextSourceRequest, references []agentsdk.ConversationContextSourceReference) error {
	if len(sources) != len(references) {
		return fmt.Errorf("authorize registered context collection: source/reference count mismatch")
	}
	if len(sources) == 0 {
		return nil
	}
	keys := contextSourceKeys(sources)
	if len(sources) == 1 {
		if err := sources[0].AuthorizeConversationContext(ctx, request, references[0]); err != nil {
			return fmt.Errorf("authorize context source %q: %w", keys[0], err)
		}
		return nil
	}
	if s.options.ContextSourceBatcher == nil {
		return fmt.Errorf("authorize registered context collection: batcher unavailable")
	}
	echoed, itemErrors, err := s.options.ContextSourceBatcher.AuthorizeConversationContexts(ctx, request, references)
	if len(echoed) != len(keys) || len(itemErrors) != len(keys) {
		return errors.Join(contextSourceBatchErrors("authorize", keys, normalizeContextSourceItemErrors(itemErrors, len(keys)), err), fmt.Errorf("registered context authorization batch returned %d identities and %d errors for %d sources", len(echoed), len(itemErrors), len(keys)))
	}
	for index, key := range echoed {
		if key != keys[index] {
			return errors.Join(contextSourceBatchErrors("authorize", keys, itemErrors, err), fmt.Errorf("registered context authorization batch identity mismatch at %d", index))
		}
	}
	return contextSourceBatchErrors("authorize", keys, itemErrors, err)
}

func (s *conversationContextUseCases) initialConversationContextSources(ctx context.Context, claim persistence.ConversationClaim) ([]agentsdk.ConversationStepMessage, *agentsdk.ConversationContextManifest, error) {
	if len(s.options.ContextSources) == 0 {
		return nil, nil, nil
	}
	request, err := s.conversationContextSourceRequest(ctx, claim, "reply", 0)
	if err != nil {
		return nil, nil, err
	}
	configured := applicableConversationContextSources(s.options.ContextSources, request)
	if len(configured) == 0 {
		return nil, nil, nil
	}
	messages, references, err := s.readConversationContextSources(ctx, claim, configured, request)
	if err != nil {
		return nil, nil, err
	}
	if err = s.authorizeConversationContextReferences(ctx, configured, request, references); err != nil {
		return nil, nil, err
	}
	return messages, &agentsdk.ConversationContextManifest{Version: 1, Sources: references, RefreshedAt: time.Now().UTC()}, nil
}

func contextSourceByKey(sources []agentsdk.ConversationContextSource) map[string]agentsdk.ConversationContextSource {
	out := make(map[string]agentsdk.ConversationContextSource, len(sources))
	for _, source := range sources {
		out[source.ConversationContextSourceDefinition().Key] = source
	}
	return out
}

func sourceMessageIndexes(messages []agentsdk.ConversationStepMessage) map[string]int {
	out := map[string]int{}
	for index, message := range messages {
		if message.ContextSourceKey != "" {
			out[message.ContextSourceKey] = index
		}
	}
	return out
}

func conversationStepMessages(input agentsdk.ConversationModelRequest) ([]agentsdk.ConversationStepMessage, error) {
	messages := make([]agentsdk.ConversationStepMessage, 0, len(input.Messages))
	keys := map[int]string{}
	if input.Context != nil {
		for _, reference := range input.Context.Sources {
			if reference.MessageIndex < 0 || reference.MessageIndex >= len(input.Messages) || keys[reference.MessageIndex] != "" {
				return nil, conversationFailure("conflict", "context_source_changed")
			}
			keys[reference.MessageIndex] = reference.Key
		}
	}
	for index, message := range input.Messages {
		key := message.ContextSourceKey
		if key == "" {
			key = keys[index]
		}
		messages = append(messages, agentsdk.ConversationStepMessage{Role: message.Role, Content: message.Content, ContentBlocks: cloneConversationContentBlocks(message.ContentBlocks), ContextSourceKey: key})
	}
	return messages, nil
}

func (s *conversationContextUseCases) refreshConversationContextSources(ctx context.Context, claim persistence.ConversationClaim, input agentsdk.ConversationStepRequest, step int) (agentsdk.ConversationStepRequest, error) {
	if input.Context == nil || len(input.Context.Sources) == 0 {
		return input, nil
	}
	request, err := s.conversationContextSourceRequest(ctx, claim, "step", step)
	if err != nil {
		return input, err
	}
	configuredSources := applicableConversationContextSources(s.options.ContextSources, request)
	if len(configuredSources) != len(input.Context.Sources) {
		return input, conversationFailure("conflict", "context_source_changed")
	}
	existingIndexes := sourceMessageIndexes(input.Messages)
	insertAt := len(input.Messages)
	for _, index := range existingIndexes {
		insertAt = min(insertAt, index)
	}
	if insertAt == len(input.Messages) {
		return input, conversationFailure("conflict", "context_source_missing")
	}
	kept := make([]agentsdk.ConversationStepMessage, 0, len(input.Messages))
	for _, message := range input.Messages {
		if message.ContextSourceKey == "" {
			kept = append(kept, message)
		}
	}
	if insertAt > len(kept) {
		insertAt = len(kept)
	}
	old := make(map[string]agentsdk.ConversationContextSourceReference, len(input.Context.Sources))
	for _, reference := range input.Context.Sources {
		old[reference.Key] = reference
	}
	updatedMessages := make([]agentsdk.ConversationStepMessage, 0, len(configuredSources))
	updatedReferences := make([]agentsdk.ConversationContextSourceReference, 0, len(configuredSources))
	changes := append([]agentsdk.ConversationContextSourceChange(nil), input.Context.Changes...)
	refreshSources := make([]agentsdk.ConversationContextSource, 0, len(configuredSources))
	if step > 0 {
		for _, configured := range configuredSources {
			if configured.ConversationContextSourceDefinition().Refresh == agentsdk.ConversationContextRefreshStep {
				refreshSources = append(refreshSources, configured)
			}
		}
	}
	refreshedMessages, refreshedReferences, err := s.readConversationContextSources(ctx, claim, refreshSources, request)
	if err != nil {
		return input, err
	}
	refreshedMessageByKey := make(map[string]agentsdk.ConversationStepMessage, len(refreshSources))
	refreshedReferenceByKey := make(map[string]agentsdk.ConversationContextSourceReference, len(refreshSources))
	for index, configured := range refreshSources {
		key := configured.ConversationContextSourceDefinition().Key
		refreshedMessageByKey[key] = refreshedMessages[index]
		refreshedReferenceByKey[key] = refreshedReferences[index]
	}
	for _, configured := range configuredSources {
		definition := configured.ConversationContextSourceDefinition()
		previous, exists := old[definition.Key]
		if !exists || previous.DefinitionHash != mustConversationDigest(definition) {
			return input, conversationFailure("conflict", "context_source_changed")
		}
		var message agentsdk.ConversationStepMessage
		var reference agentsdk.ConversationContextSourceReference
		if definition.Refresh == agentsdk.ConversationContextRefreshStep && step > 0 {
			message, reference = refreshedMessageByKey[definition.Key], refreshedReferenceByKey[definition.Key]
			if previous.Version == reference.Version && previous.ContentHash != reference.ContentHash {
				return input, conversationFailure("conflict", "context_source_changed")
			}
			if previous.Version != reference.Version {
				changes = append(changes, agentsdk.ConversationContextSourceChange{Key: definition.Key, PreviousVersion: previous.Version, CurrentVersion: reference.Version, ChangedAt: time.Now().UTC()})
			}
		} else {
			index, ok := existingIndexes[definition.Key]
			if !ok || index >= len(input.Messages) || mustConversationDigest(input.Messages[index].Content) != previous.MessageHash {
				return input, conversationFailure("conflict", "context_source_changed")
			}
			message, reference = input.Messages[index], previous
		}
		updatedMessages, updatedReferences = append(updatedMessages, message), append(updatedReferences, reference)
	}
	if err = s.authorizeConversationContextReferences(ctx, configuredSources, request, updatedReferences); err != nil {
		return input, err
	}
	if len(changes) > 64 {
		changes = append([]agentsdk.ConversationContextSourceChange(nil), changes[len(changes)-64:]...)
	}
	result := append([]agentsdk.ConversationStepMessage(nil), kept[:insertAt]...)
	for index := range updatedReferences {
		updatedReferences[index].MessageIndex = insertAt + index
		result = append(result, updatedMessages[index])
	}
	result = append(result, kept[insertAt:]...)
	input.Messages = result
	input.Context = &agentsdk.ConversationContextManifest{Version: 1, Sources: updatedReferences, Changes: changes, RefreshedAt: time.Now().UTC()}
	for _, reference := range updatedReferences {
		input.ContextSources = mergeConversationSources(input.ContextSources, reference.Sources)
	}
	return input, nil
}

func finalizeConversationModelContext(input *agentsdk.ConversationModelRequest, limit int) error {
	if input.Context != nil {
		stable, dynamic := []any{}, []any{}
		byKey := map[string]agentsdk.ConversationContextSourceReference{}
		for _, reference := range input.Context.Sources {
			byKey[reference.Key] = reference
		}
		prefixOpen := true
		for _, message := range input.Messages {
			reference, registered := byKey[message.ContextSourceKey]
			if prefixOpen && (!registered || reference.StablePrefix) && message.Role == "system" {
				stable = append(stable, message.Role, message.Content)
				continue
			}
			prefixOpen = false
			dynamic = append(dynamic, message.Role, message.Content)
		}
		input.Context.StablePrefixHash = mustConversationDigest(stable)
		input.Context.DynamicHash = mustConversationDigest(dynamic)
	}
	inputBytes, err := conversationContextSize(input.Messages)
	if err != nil {
		return err
	}
	input.ContextWindow = &agentsdk.ConversationContextWindow{LimitBytes: limit, InputBytes: inputBytes, ProviderSerialized: false}
	input.ContextWindow.PressurePermille = min(1000, input.ContextWindow.InputBytes*1000/max(1, limit))
	return nil
}

func (s *conversationContextUseCases) authorizeRegisteredConversationContextSources(ctx context.Context, claim persistence.ConversationClaim, manifest *agentsdk.ConversationContextManifest, messages []agentsdk.ConversationStepMessage, purpose string, step int) ([]agentsdk.ConversationRunReference, error) {
	if manifest == nil || len(manifest.Sources) == 0 {
		return nil, nil
	}
	request, err := s.conversationContextSourceRequest(ctx, claim, purpose, step)
	if err != nil {
		return nil, err
	}
	configured := applicableConversationContextSources(s.options.ContextSources, request)
	registered := contextSourceByKey(configured)
	if len(registered) != len(manifest.Sources) {
		return nil, conversationFailure("conflict", "context_source_changed")
	}
	seen := map[string]bool{}
	var roots []agentsdk.ConversationRunReference
	orderedSources := make([]agentsdk.ConversationContextSource, 0, len(manifest.Sources))
	orderedReferences := make([]agentsdk.ConversationContextSourceReference, 0, len(manifest.Sources))
	for _, reference := range manifest.Sources {
		source, ok := registered[reference.Key]
		if !ok || seen[reference.Key] || mustConversationDigest(source.ConversationContextSourceDefinition()) != reference.DefinitionHash || reference.MessageIndex < 0 || reference.MessageIndex >= len(messages) || messages[reference.MessageIndex].ContextSourceKey != reference.Key || mustConversationDigest(messages[reference.MessageIndex].Content) != reference.MessageHash {
			return nil, conversationFailure("conflict", "context_source_changed")
		}
		seen[reference.Key] = true
		orderedSources = append(orderedSources, source)
		orderedReferences = append(orderedReferences, reference)
		roots = mergeConversationSources(roots, reference.Sources)
	}
	if err = s.authorizeConversationContextReferences(ctx, orderedSources, request, orderedReferences); err != nil {
		return nil, err
	}
	return roots, nil
}

func (s *conversationContextUseCases) reauthorizeConversationContextSources(ctx context.Context, claim persistence.ConversationClaim, manifest *agentsdk.ConversationContextManifest, messages []agentsdk.ConversationStepMessage, purpose string, step int) error {
	_, err := s.authorizeRegisteredConversationContextSources(ctx, claim, manifest, messages, purpose, step)
	return err
}

func updateConversationContextHashes(input *agentsdk.ConversationStepRequest) {
	if input.Context == nil {
		return
	}
	stable := []any{input.ModelIdentity, input.Tools}
	dynamic := []any{}
	byKey := map[string]agentsdk.ConversationContextSourceReference{}
	for _, reference := range input.Context.Sources {
		byKey[reference.Key] = reference
	}
	for _, message := range input.Messages {
		if reference, ok := byKey[message.ContextSourceKey]; ok && reference.StablePrefix {
			stable = append(stable, message.Role, message.Content)
			continue
		}
		if len(dynamic) == 0 && message.ContextSourceKey == "" && message.Role == "system" {
			stable = append(stable, message.Role, message.Content)
			continue
		}
		dynamic = append(dynamic, message.Role, message.Content, message.ToolCalls, message.ToolCallID)
	}
	input.Context.StablePrefixHash = mustConversationDigest(stable)
	input.Context.DynamicHash = mustConversationDigest(dynamic)
}
