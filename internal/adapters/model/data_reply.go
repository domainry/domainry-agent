package model

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

// GenerateDataReply accepts only application policy and external data. It
// never treats retrieved records as principal input or accepts a caller's
// trust manifest. Ordinary conversation requests still require sealed input.
func (m *ConversationModel) GenerateDataReply(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	var zero agentsdk.ConversationModelResult
	if in.Purpose != "reply" || in.MaxOutputBytes < 1 || len(in.Messages) != 2 ||
		in.Context != nil || in.Sources != nil || in.ContextWindow != nil || in.MemoryContext != nil ||
		in.Messages[0].ContextSourceKey != "" || in.Messages[1].ContextSourceKey != "" ||
		in.Messages[0].Role != "system" || strings.TrimSpace(in.Messages[0].Content) == "" ||
		in.Messages[1].Role != agentharness.ContextDataRole || !utf8.ValidString(in.Messages[1].Content) ||
		len(in.Messages[0].ContentBlocks) != 0 || len(in.Messages[1].ContentBlocks) != 0 ||
		strings.TrimSpace(in.IdempotencyKey) != in.IdempotencyKey {
		return zero, errors.New("invalid application data reply request")
	}
	scope, err := agentharness.ContextScopeDigest("application-data", in.IdempotencyKey)
	if err != nil {
		return zero, errors.New("invalid application data reply scope")
	}
	payload := json.RawMessage(in.Messages[1].Content)
	digest := agentharness.NewDigest(payload)
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID:          agentharness.FragmentID("application-data-" + string(digest)[:32]),
		Kind:        agentharness.ContextKindData,
		Trust:       agentharness.ContextTrustUntrustedData,
		ScopeDigest: scope,
		Origin: agentharness.ContextOrigin{
			Class: agentharness.ContextOriginExternalData, Locator: "application:data", Revision: string(digest), Digest: digest,
		},
	}, payload)
	if err != nil {
		return zero, errors.New("invalid external application data")
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		return zero, errors.New("expected an application data object without a context manifest")
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return zero, errors.New("cannot encode application data")
	}
	in.Messages = []agentsdk.ConversationModelMessage{in.Messages[0], {Role: agentharness.ContextDataRole, Content: string(raw)}}
	reply, err := m.readConversation(ctx, in)
	if err != nil {
		return zero, err
	}
	if reply.refused {
		return zero, conversationModelRefusal(reply.Usage)
	}
	return reply.validatedText(in.MaxOutputBytes)
}
