package application

import (
	"encoding/json"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

const conversationContextContributorVersion = "harn-070.v1"

func conversationMemoryContextMessage(authority agentsdk.ConversationAuthority, conversationID, attemptID string, snapshot agentsdk.MemoryContextSnapshot) (agentsdk.ConversationModelMessage, error) {
	harnessSnapshot, err := enterprisememory.ToHarnessSnapshot(snapshot, attemptID)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, err
	}
	scopeDigest, err := agentharness.ContextScopeDigest(authority.RuntimeID, authority.TenantID, authority.UserID, conversationID)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, fmt.Errorf("compile Conversation Memory Context scope: %w", err)
	}
	contributor, err := agentharness.NewMemoryContextContributor(2*agentharness.MemoryMaximumBytes + 16<<10)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, err
	}
	envelope, err := contributor.Envelope(harnessSnapshot, scopeDigest, harnessSnapshot.FrozenAt)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, err
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, fmt.Errorf("encode Conversation Memory Context envelope: %w", err)
	}
	return agentsdk.ConversationModelMessage{Role: agentharness.ContextDataRole, Content: string(raw)}, nil
}

type conversationContextMessageView struct {
	role             string
	content          string
	contextSourceKey string
}

// conversationContextManifestIndex compiles the frozen manifest once per
// model input. Descriptor resolution is then O(1) per fragment instead of
// rescanning every source for every message.
type conversationContextManifestIndex struct {
	byKey map[string]agentsdk.ConversationContextSourceReference
}

func newConversationContextManifestIndex(manifest *agentsdk.ConversationContextManifest) (conversationContextManifestIndex, error) {
	index := conversationContextManifestIndex{}
	if manifest == nil || len(manifest.Sources) == 0 {
		return index, nil
	}
	index.byKey = make(map[string]agentsdk.ConversationContextSourceReference, len(manifest.Sources))
	for _, reference := range manifest.Sources {
		if reference.Key == "" {
			return conversationContextManifestIndex{}, fmt.Errorf("context manifest contains an empty source key")
		}
		if _, duplicate := index.byKey[reference.Key]; duplicate {
			return conversationContextManifestIndex{}, fmt.Errorf("context manifest contains duplicate source %q", reference.Key)
		}
		index.byKey[reference.Key] = reference
	}
	return index, nil
}

func (index conversationContextManifestIndex) source(key string) (agentsdk.ConversationContextSourceReference, bool) {
	reference, found := index.byKey[key]
	return reference, found
}

func conversationContextContributorKey(message conversationContextMessageView, fragment agentharness.ContextFragment) string {
	if message.contextSourceKey != "" {
		return "product-context." + message.contextSourceKey
	}
	origin := fragment.Origin()
	policySuffix := "." + string(origin.Class) + "." + string(fragment.Trust())
	locator := fragment.Origin().Locator
	if prefix, _, found := strings.Cut(locator, ":"); found && prefix != "" {
		key := prefix + policySuffix
		if len(key) <= 128 {
			return key
		}
		return "origin." + string(agentharness.NewDigest([]byte(prefix)))[:32] + policySuffix
	}
	return "origin" + policySuffix
}

func conversationContextFragmentFromMessage(message conversationContextMessageView) (agentharness.ContextFragment, bool, error) {
	raw := []byte(message.content)
	switch message.role {
	case agentharness.ContextControlRole:
		fragment, err := agentharness.DecodeContextPolicyFragment(raw)
		return fragment, err == nil, err
	case agentharness.ContextDataRole:
		fragment, err := agentharness.DecodeContextDataFragment(raw)
		return fragment, err == nil, err
	case "system":
		fragment, err := agentharness.DecodeContextPolicyFragment(raw)
		if err == nil {
			return fragment, true, nil
		}
		if message.contextSourceKey != "" {
			return agentharness.ContextFragment{}, false, fmt.Errorf("registered policy context %q is not a valid fragment: %w", message.contextSourceKey, err)
		}
		return agentharness.ContextFragment{}, false, nil
	case "user", "assistant", "tool":
		fragment, err := agentharness.DecodeContextDataFragment(raw)
		if err == nil {
			return fragment, true, nil
		}
		if message.contextSourceKey != "" {
			return agentharness.ContextFragment{}, false, fmt.Errorf("registered data context %q is not a valid fragment: %w", message.contextSourceKey, err)
		}
		return agentharness.ContextFragment{}, false, nil
	default:
		return agentharness.ContextFragment{}, false, fmt.Errorf("unsupported model context role %q", message.role)
	}
}

func (s *conversationContextUseCases) conversationContextContributorDescriptor(message conversationContextMessageView, fragment agentharness.ContextFragment, manifest conversationContextManifestIndex, contextLimit int) (agentharness.ContextContributorDescriptor, error) {
	key := conversationContextContributorKey(message, fragment)
	stability, refresh := agentharness.ContextStabilityRun, agentharness.ContextRefreshRun
	priority := 1_000
	optional := strings.HasPrefix(key, "memory") || strings.HasPrefix(key, "recall") || strings.HasPrefix(key, "conversation-recall")
	maxBytes := contextLimit
	if maxBytes < 1 {
		maxBytes = s.options.ContextBytes
	}
	if fragment.Trust() == agentharness.ContextTrustPolicyInstruction {
		stability, refresh, priority = agentharness.ContextStabilityImmutable, agentharness.ContextRefreshNever, 10_000
	}
	if fragment.Origin().Class == agentharness.ContextOriginPeerOutput || fragment.Origin().Class == agentharness.ContextOriginToolOutput {
		stability, refresh = agentharness.ContextStabilityStep, agentharness.ContextRefreshStep
	}
	if message.contextSourceKey != "" {
		reference, found := manifest.source(message.contextSourceKey)
		if !found {
			return agentharness.ContextContributorDescriptor{}, fmt.Errorf("context source %q has no frozen manifest entry", message.contextSourceKey)
		}
		priority = 5_000 - reference.Order
		switch reference.Refresh {
		case agentsdk.ConversationContextRefreshRun:
			stability, refresh = agentharness.ContextStabilityRun, agentharness.ContextRefreshRun
		case agentsdk.ConversationContextRefreshStep:
			stability, refresh = agentharness.ContextStabilityStep, agentharness.ContextRefreshStep
		default:
			return agentharness.ContextContributorDescriptor{}, fmt.Errorf("context source %q has invalid refresh policy %q", reference.Key, reference.Refresh)
		}
	}
	return agentharness.NewContextContributorDescriptor(agentharness.ContextContributorDescriptorSpec{
		Key: key, Version: conversationContextContributorVersion, Stability: stability, Refresh: refresh,
		Authorization: agentharness.ContextAuthorizationCurrent, Trust: fragment.Trust(), Lineage: agentharness.ContextLineageRequired,
		Priority: priority, MaxBytes: maxBytes, Optional: optional,
	})
}

func (s *conversationContextUseCases) buildConversationContextContributions(messages []conversationContextMessageView, manifest *agentsdk.ConversationContextManifest, contextLimit int, capturedAt int64) (agentharness.ContextBuild, error) {
	manifestIndex, err := newConversationContextManifestIndex(manifest)
	if err != nil {
		return agentharness.ContextBuild{}, err
	}
	contributions := make([]agentharness.ContextContribution, 0, len(messages))
	for _, message := range messages {
		fragment, found, err := conversationContextFragmentFromMessage(message)
		if err != nil {
			return agentharness.ContextBuild{}, err
		}
		if !found {
			continue
		}
		descriptor, err := s.conversationContextContributorDescriptor(message, fragment, manifestIndex, contextLimit)
		if err != nil {
			return agentharness.ContextBuild{}, err
		}
		contribution, err := agentharness.NewContextContribution(descriptor, fragment, capturedAt)
		if err != nil {
			return agentharness.ContextBuild{}, fmt.Errorf("bind context contribution %q: %w", descriptor.Key(), err)
		}
		contributions = append(contributions, contribution)
	}
	if len(contributions) == 0 {
		return agentharness.ContextBuild{}, nil
	}
	builder, err := agentharness.NewContextBuilder(contextLimit)
	if err != nil {
		return agentharness.ContextBuild{}, err
	}
	build, err := builder.Build(contributions)
	if err != nil {
		return agentharness.ContextBuild{}, fmt.Errorf("compose model context contributions: %w", err)
	}
	// Product compaction has already selected the exact frozen Model input. The
	// generic builder may not silently trim that persisted request at admission;
	// a changed selection requires a new immutable input revision.
	if len(build.Omitted()) != 0 {
		return agentharness.ContextBuild{}, fmt.Errorf("frozen model context requires a new input revision: %w", agentharness.ErrContextBudgetExceeded)
	}
	return build, nil
}

func modelContextMessageViews(messages []agentsdk.ConversationModelMessage) []conversationContextMessageView {
	views := make([]conversationContextMessageView, len(messages))
	for index, message := range messages {
		views[index] = conversationContextMessageView{role: message.Role, content: message.Content, contextSourceKey: message.ContextSourceKey}
	}
	return views
}

func stepContextMessageViews(messages []agentsdk.ConversationStepMessage) []conversationContextMessageView {
	views := make([]conversationContextMessageView, len(messages))
	for index, message := range messages {
		views[index] = conversationContextMessageView{role: message.Role, content: message.Content, contextSourceKey: message.ContextSourceKey}
	}
	return views
}

func admitConversationContextBuild(build agentharness.ContextBuild, authorizationEpoch string, evaluatedAt int64) error {
	bundle := build.Bundle()
	if bundle.Len() == 0 {
		return nil
	}
	fragments := bundle.Fragments()
	evidence := make([]agentharness.ContextAdmissionEvidence, len(fragments))
	for index, fragment := range fragments {
		validUntil := evaluatedAt
		if fragment.ExpiresAt() != 0 && fragment.ExpiresAt() < validUntil {
			validUntil = fragment.ExpiresAt()
		}
		evidence[index] = agentharness.ContextAdmissionEvidence{
			FragmentID: fragment.ID(), FragmentDigest: fragment.Digest(), ScopeDigest: fragment.ScopeDigest(),
			SourceRevision: fragment.Origin().Revision, AuthorizationEpoch: authorizationEpoch,
			EvaluatedAt: evaluatedAt, ValidUntil: validUntil,
		}
	}
	if _, err := agentharness.AdmitContext(bundle, evaluatedAt, evidence); err != nil {
		return fmt.Errorf("admit model context fragments: %w", err)
	}
	return nil
}

func (s *conversationContextUseCases) admitConversationModelContext(input agentsdk.ConversationModelRequest, authorizationEpoch string, evaluatedAt int64) error {
	limit := s.options.ContextBytes
	if input.ContextWindow != nil && input.ContextWindow.LimitBytes > 0 {
		limit = input.ContextWindow.LimitBytes
	}
	build, err := s.buildConversationContextContributions(modelContextMessageViews(input.Messages), input.Context, limit, evaluatedAt)
	if err != nil {
		return err
	}
	return admitConversationContextBuild(build, authorizationEpoch, evaluatedAt)
}

func (s *conversationContextUseCases) admitConversationStepContext(input agentsdk.ConversationStepRequest, authorizationEpoch string, evaluatedAt int64) error {
	build, err := s.buildConversationContextContributions(stepContextMessageViews(input.Messages), input.Context, s.options.ContextBytes, evaluatedAt)
	if err != nil {
		return err
	}
	return admitConversationContextBuild(build, authorizationEpoch, evaluatedAt)
}
