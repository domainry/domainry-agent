package model

import (
	"encoding/json"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

type taskContextObjectSpec struct {
	Role        string
	IDPrefix    string
	Kind        agentharness.ContextKind
	Trust       agentharness.ContextTrust
	OriginClass agentharness.ContextOriginClass
	Locator     string
	Revision    string
	Payload     any
}

// taskContextObjectMessage binds Task model data to the same immutable Harness
// trust contract used by Conversation. Task adapters choose the scope because
// the SDK request intentionally carries no ConversationAuthority DTO.
func taskContextObjectContent(request agentsdk.TaskRequest, spec taskContextObjectSpec) (string, error) {
	payloadRaw, err := json.Marshal(spec.Payload)
	if err != nil {
		return "", fmt.Errorf("encode %s task context payload: %w", spec.IDPrefix, err)
	}
	scopeParts := []string{request.TenantID, request.TaskRunID}
	if request.Identity.Execution.UserID != "" {
		scopeParts = append(scopeParts, request.Identity.Execution.UserID)
	}
	scopeDigest, err := agentharness.ContextScopeDigest(scopeParts...)
	if err != nil {
		return "", fmt.Errorf("compile %s task context scope: %w", spec.IDPrefix, err)
	}
	payloadDigest := agentharness.NewDigest(payloadRaw)
	revision := spec.Revision
	if revision == "" {
		revision = string(payloadDigest)
	}
	identity := agentharness.NewDigest([]byte(spec.IDPrefix + "\x00" + spec.Locator + "\x00" + revision + "\x00" + string(payloadDigest)))
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID:          agentharness.FragmentID(spec.IDPrefix + "-" + string(identity)[:32]),
		Kind:        spec.Kind,
		Trust:       spec.Trust,
		ScopeDigest: scopeDigest,
		Origin: agentharness.ContextOrigin{
			Class: spec.OriginClass, Locator: spec.Locator, Revision: revision, Digest: payloadDigest,
		},
	}, spec.Payload)
	if err != nil {
		return "", fmt.Errorf("freeze %s task context fragment: %w", spec.IDPrefix, err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		return "", fmt.Errorf("create %s task context envelope: %w", spec.IDPrefix, err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return "", fmt.Errorf("encode %s task context envelope: %w", spec.IDPrefix, err)
	}
	return string(raw), nil
}

func taskContextObjectMessage(request agentsdk.TaskRequest, spec taskContextObjectSpec) (agentsdk.ConversationModelMessage, error) {
	content, err := taskContextObjectContent(request, spec)
	if err != nil {
		return agentsdk.ConversationModelMessage{}, err
	}
	return agentsdk.ConversationModelMessage{Role: spec.Role, Content: content}, nil
}

func taskContextObjectStepMessage(request agentsdk.TaskRequest, spec taskContextObjectSpec) (agentsdk.ConversationStepMessage, error) {
	content, err := taskContextObjectContent(request, spec)
	if err != nil {
		return agentsdk.ConversationStepMessage{}, err
	}
	return agentsdk.ConversationStepMessage{Role: spec.Role, Content: content}, nil
}

func taskControlModelMessage(request agentsdk.TaskRequest, idPrefix, locator string, payload any) (agentsdk.ConversationModelMessage, error) {
	return taskContextObjectMessage(request, taskContextObjectSpec{
		Role: agentharness.ContextControlRole, IDPrefix: idPrefix,
		Kind: agentharness.ContextKindPolicy, Trust: agentharness.ContextTrustPolicyInstruction,
		OriginClass: agentharness.ContextOriginCodePolicy, Locator: locator, Payload: payload,
	})
}

func taskControlStepMessage(request agentsdk.TaskRequest, idPrefix, locator string, payload any) (agentsdk.ConversationStepMessage, error) {
	return taskContextObjectStepMessage(request, taskContextObjectSpec{
		Role: agentharness.ContextControlRole, IDPrefix: idPrefix,
		Kind: agentharness.ContextKindPolicy, Trust: agentharness.ContextTrustPolicyInstruction,
		OriginClass: agentharness.ContextOriginCodePolicy, Locator: locator, Payload: payload,
	})
}
