package application

import (
	"encoding/json"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

type conversationContextObjectSpec struct {
	Authority      agentsdk.ConversationAuthority
	ConversationID string
	IDPrefix       string
	Kind           agentharness.ContextKind
	Trust          agentharness.ContextTrust
	OriginClass    agentharness.ContextOriginClass
	Locator        string
	Revision       string
	Payload        any
}

// conversationContextObjectContent freezes object-shaped model data once and
// binds its exact top-level fields to code-owned trust, origin and scope. The
// returned JSON contains the payload only once; _context is its immutable
// manifest, not another copy of the value.
func conversationContextObjectContent(spec conversationContextObjectSpec) (string, error) {
	payloadRaw, err := json.Marshal(spec.Payload)
	if err != nil {
		return "", fmt.Errorf("encode %s context payload: %w", spec.IDPrefix, err)
	}
	scopeDigest, err := agentharness.ContextScopeDigest(
		spec.Authority.RuntimeID,
		spec.Authority.TenantID,
		spec.Authority.UserID,
		spec.ConversationID,
	)
	if err != nil {
		return "", fmt.Errorf("compile %s context scope: %w", spec.IDPrefix, err)
	}
	payloadDigest := agentharness.NewDigest(payloadRaw)
	revision := spec.Revision
	if revision == "" {
		// Dynamic derived context (for example the current persisted run-plan
		// state) has no independent source revision. Bind its revision to the
		// exact canonical payload instead of asking callers to marshal it again
		// merely to compute an identity.
		revision = string(payloadDigest)
	}
	identity := agentharness.NewDigest([]byte(spec.IDPrefix + "\x00" + spec.Locator + "\x00" + revision + "\x00" + string(payloadDigest)))
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID:          agentharness.FragmentID(spec.IDPrefix + "-" + string(identity)[:32]),
		Kind:        spec.Kind,
		Trust:       spec.Trust,
		ScopeDigest: scopeDigest,
		Origin: agentharness.ContextOrigin{
			Class:    spec.OriginClass,
			Locator:  spec.Locator,
			Revision: revision,
			Digest:   payloadDigest,
		},
	}, spec.Payload)
	if err != nil {
		return "", fmt.Errorf("freeze %s context fragment: %w", spec.IDPrefix, err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		return "", fmt.Errorf("create %s context envelope: %w", spec.IDPrefix, err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return "", fmt.Errorf("encode %s context envelope: %w", spec.IDPrefix, err)
	}
	return string(raw), nil
}

func conversationContextObjectMessage(spec conversationContextObjectSpec) (agentsdk.ConversationModelMessage, error) {
	content, err := conversationContextObjectContent(spec)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, err
	}
	return agentsdk.ConversationModelMessage{Role: agentharness.ContextDataRole, Content: content}, nil
}

func conversationContextObjectStepMessage(spec conversationContextObjectSpec) (agentsdk.ConversationStepMessage, error) {
	content, err := conversationContextObjectContent(spec)
	if err != nil {
		return agentsdk.ConversationStepMessage{}, err
	}
	return agentsdk.ConversationStepMessage{Role: agentharness.ContextDataRole, Content: content}, nil
}

func conversationContextPolicyStepMessage(spec conversationContextObjectSpec) (agentsdk.ConversationStepMessage, error) {
	if spec.Kind != agentharness.ContextKindPolicy || spec.Trust != agentharness.ContextTrustPolicyInstruction || spec.OriginClass != agentharness.ContextOriginCodePolicy && spec.OriginClass != agentharness.ContextOriginDeploymentPolicy {
		return agentsdk.ConversationStepMessage{}, fmt.Errorf("compile %s context policy: invalid trust boundary", spec.IDPrefix)
	}
	content, err := conversationContextObjectContent(spec)
	if err != nil {
		return agentsdk.ConversationStepMessage{}, err
	}
	return agentsdk.ConversationStepMessage{Role: agentharness.ContextControlRole, Content: content}, nil
}

func conversationContextPolicyModelMessage(spec conversationContextObjectSpec) (agentsdk.ConversationModelMessage, error) {
	if spec.Kind != agentharness.ContextKindPolicy || spec.Trust != agentharness.ContextTrustPolicyInstruction || spec.OriginClass != agentharness.ContextOriginCodePolicy && spec.OriginClass != agentharness.ContextOriginDeploymentPolicy {
		return agentsdk.ConversationModelMessage{}, fmt.Errorf("compile %s context policy: invalid trust boundary", spec.IDPrefix)
	}
	content, err := conversationContextObjectContent(spec)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, err
	}
	return agentsdk.ConversationModelMessage{Role: agentharness.ContextControlRole, Content: content}, nil
}

// conversationContextObjectType returns a routing discriminator only after the
// complete code-owned manifest and payload digest have been validated. Callers
// must not classify internal data by matching an untrusted string prefix.
func conversationContextObjectType(content string) (string, bool) {
	var envelope agentharness.ContextObjectEnvelope
	if err := json.Unmarshal([]byte(content), &envelope); err != nil {
		return "", false
	}
	var header struct {
		ContextType string `json:"context_type"`
	}
	if err := json.Unmarshal([]byte(content), &header); err != nil || header.ContextType == "" {
		return "", false
	}
	return header.ContextType, true
}

func conversationContextAttachmentBlocks(blocks []agentsdk.ConversationContentBlock) (metadata, provider []agentsdk.ConversationContentBlock) {
	metadata = make([]agentsdk.ConversationContentBlock, 0, len(blocks))
	provider = make([]agentsdk.ConversationContentBlock, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" {
			continue
		}
		providerBlock := cloneConversationContentBlocks([]agentsdk.ConversationContentBlock{block})[0]
		metadataBlock := providerBlock
		if providerBlock.Image != nil {
			image := *providerBlock.Image
			image.Data = nil
			metadataBlock.Image = &image
		}
		if providerBlock.File != nil {
			file := *providerBlock.File
			file.Data = nil
			metadataBlock.File = &file
		}
		metadata = append(metadata, metadataBlock)
		provider = append(provider, providerBlock)
	}
	return metadata, provider
}
