package application

import (
	"context"
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type conversationToolAuthorizationCollectionProbe struct {
	singularCalls int
	batchCalls    int
	itemCause     error
	malformed     bool
}

func (probe *conversationToolAuthorizationCollectionProbe) AuthorizeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	probe.singularCalls++
	return agentsdk.ConversationToolAuthorization{Granted: request.Definition.Key != "denied", Revision: request.Definition.Key}, nil
}

func (probe *conversationToolAuthorizationCollectionProbe) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	probe.batchCalls++
	if probe.malformed {
		return make([]agentsdk.ConversationToolAuthorization, len(requests)-1), nil, nil
	}
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	itemErrors := make([]error, len(requests))
	for index, request := range requests {
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: request.Definition.Key != "denied", Revision: request.Definition.Key}
	}
	if probe.itemCause != nil && len(itemErrors) > 1 {
		itemErrors[1] = probe.itemCause
	}
	return authorizations, itemErrors, nil
}

type singularConversationToolAuthorizationProbe struct{ calls int }

func (probe *singularConversationToolAuthorizationProbe) AuthorizeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	probe.calls++
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: request.Definition.Key}, nil
}

func conversationToolAuthorizationDefinitions(count int) []agentsdk.ConversationToolDefinition {
	definitions := make([]agentsdk.ConversationToolDefinition, count)
	for index := range definitions {
		definitions[index] = agentsdk.ConversationToolDefinition{Key: "tool_" + string(rune('a'+index)), Version: "1", ActionKey: "test.read"}
	}
	return definitions
}

func TestConversationToolAuthorizationCollectionUsesOneRealBatch(t *testing.T) {
	probe := &conversationToolAuthorizationCollectionProbe{}
	definitions := conversationToolAuthorizationDefinitions(10)
	authorizations, err := newConversationToolAuthorizationCollection(probe).Authorize(t.Context(), agentsdk.ConversationAuthority{Known: true, TenantID: "tenant", UserID: "user"}, definitions)
	if err != nil {
		t.Fatal(err)
	}
	if probe.batchCalls != 1 || probe.singularCalls != 0 || len(authorizations) != len(definitions) {
		t.Fatalf("batch/singular/results=%d/%d/%d", probe.batchCalls, probe.singularCalls, len(authorizations))
	}
	for index, authorization := range authorizations {
		if !authorization.Granted || authorization.Revision != definitions[index].Key {
			t.Fatalf("authorization %d=%+v", index, authorization)
		}
	}
}

func TestConversationToolAuthorizationCollectionDoesNotEmulateMissingBatch(t *testing.T) {
	probe := &singularConversationToolAuthorizationProbe{}
	_, err := newConversationToolAuthorizationCollection(probe).Authorize(t.Context(), agentsdk.ConversationAuthority{Known: true}, conversationToolAuthorizationDefinitions(2))
	if err == nil || probe.calls != 0 {
		t.Fatalf("error=%v singular calls=%d", err, probe.calls)
	}
	authorizations, err := newConversationToolAuthorizationCollection(probe).Authorize(t.Context(), agentsdk.ConversationAuthority{Known: true}, conversationToolAuthorizationDefinitions(1))
	if err != nil || probe.calls != 1 || len(authorizations) != 1 || !authorizations[0].Granted {
		t.Fatalf("one item authorizations=%+v error=%v calls=%d", authorizations, err, probe.calls)
	}
}

func TestConversationToolAuthorizationCollectionPreservesItemCauseAndRejectsMalformedResult(t *testing.T) {
	cause := errors.New("authorization backend failed")
	probe := &conversationToolAuthorizationCollectionProbe{itemCause: cause}
	_, err := newConversationToolAuthorizationCollection(probe).Authorize(t.Context(), agentsdk.ConversationAuthority{Known: true}, conversationToolAuthorizationDefinitions(2))
	if !errors.Is(err, cause) {
		t.Fatalf("item cause lost: %v", err)
	}
	probe = &conversationToolAuthorizationCollectionProbe{malformed: true}
	_, err = newConversationToolAuthorizationCollection(probe).Authorize(t.Context(), agentsdk.ConversationAuthority{Known: true}, conversationToolAuthorizationDefinitions(2))
	if err == nil {
		t.Fatal("malformed batch result accepted")
	}
}

func TestPersonalConversationCatalogUsesOneAuthorizationBatch(t *testing.T) {
	probe := &conversationToolAuthorizationCollectionProbe{}
	host := &PersonalConversationHost{repo: privatePeerSources{}, authorizer: probe}
	definitions, err := host.ConversationTools(t.Context(), agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if probe.batchCalls != 1 || probe.singularCalls != 0 || len(definitions) < 2 {
		t.Fatalf("batch/singular/definitions=%d/%d/%d", probe.batchCalls, probe.singularCalls, len(definitions))
	}
}
