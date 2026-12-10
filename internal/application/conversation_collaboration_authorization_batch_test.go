package application

import (
	"context"
	"errors"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type collaborationAuthorizationBatchProbe struct {
	singularCalls int
	batchCalls    int
	widths        []int
	itemErrorAt   int
	itemCause     error
	malformed     bool
}

type singularOnlyCollaborationPolicy struct{}

type collaborationAuthorizationListRepository struct {
	persistence.ConversationRepository
	persistence.ConversationCollaborationRepository
	persistence.ConversationTaskReadRepository
	items              []sdk.ConversationDelegation
	conversations      []sdk.Conversation
	tasks              []sdk.ConversationTask
	delegationBatches  int
	delegationBatchLen []int
}

func (repo *collaborationAuthorizationListRepository) ConversationDelegations(context.Context, string, sdk.ConversationAuthority) ([]sdk.ConversationDelegation, error) {
	return append([]sdk.ConversationDelegation(nil), repo.items...), nil
}

func (repo *collaborationAuthorizationListRepository) List(context.Context, sdk.ConversationQuery, sdk.ConversationAuthority) (sdk.ConversationPage, error) {
	return sdk.ConversationPage{Items: append([]sdk.Conversation(nil), repo.conversations...)}, nil
}

func (repo *collaborationAuthorizationListRepository) ConversationDelegationBatch(_ context.Context, queries []dataaccess.ConversationDelegationQuery) ([]dataaccess.ConversationDelegationResult, error) {
	repo.delegationBatches++
	repo.delegationBatchLen = append(repo.delegationBatchLen, len(queries))
	byID := make(map[string]sdk.ConversationDelegation, len(repo.items))
	for _, item := range repo.items {
		byID[item.ID] = item
	}
	results := make([]dataaccess.ConversationDelegationResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationDelegationResult{Query: query, Delegation: byID[query.DelegationID]}
	}
	return results, nil
}

func (repo *collaborationAuthorizationListRepository) ConversationTasks(context.Context, sdk.ConversationTaskQuery, sdk.ConversationAuthority) (persistence.ConversationTaskRecordPage, error) {
	return persistence.ConversationTaskRecordPage{Items: append([]sdk.ConversationTask(nil), repo.tasks...), Complete: true}, nil
}

func (singularOnlyCollaborationPolicy) AuthorizeConversationCollaboration(_ context.Context, request sdk.ConversationCollaborationAuthorizationRequest) (sdk.ConversationCollaborationAuthorization, error) {
	return sdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...)}, nil
}

func (probe *collaborationAuthorizationBatchProbe) AuthorizeConversationCollaboration(_ context.Context, request sdk.ConversationCollaborationAuthorizationRequest) (sdk.ConversationCollaborationAuthorization, error) {
	probe.singularCalls++
	return sdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...), Revision: "singular"}, nil
}

func (probe *collaborationAuthorizationBatchProbe) AuthorizeConversationCollaborations(_ context.Context, requests []sdk.ConversationCollaborationAuthorizationRequest) ([]sdk.ConversationCollaborationAuthorization, []error, error) {
	probe.batchCalls++
	probe.widths = append(probe.widths, len(requests))
	decisions := make([]sdk.ConversationCollaborationAuthorization, len(requests))
	itemErrors := make([]error, len(requests))
	for index, request := range requests {
		decisions[index] = sdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...), Revision: "batch"}
		if probe.itemCause != nil && index == probe.itemErrorAt {
			itemErrors[index] = probe.itemCause
		}
	}
	if probe.malformed {
		decisions = decisions[:len(decisions)-1]
	}
	return decisions, itemErrors, nil
}

func TestCollaborationAuthorizationCollectionUsesOneBatchAndNoSingularCalls(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	probe := &collaborationAuthorizationBatchProbe{itemErrorAt: -1}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, options: ConversationOptions{CollaborationAuthorizer: probe}}})
	delegations := make([]sdk.ConversationDelegation, 10)
	items := make([]conversationCollaborationAuthorizationItem, len(delegations))
	for index := range delegations {
		delegations[index] = sdk.ConversationDelegation{ID: fmt.Sprintf("delegation-%02d", index), OwnerUserID: authority.UserID}
		items[index] = conversationCollaborationAuthorizationItem{operations: []string{"view", "execution_read"}, delegation: &delegations[index]}
	}
	decisions, itemErrors, err := service.collaborationAuthorizationCollection(t.Context(), items, authority)
	if err != nil {
		t.Fatal(err)
	}
	if probe.batchCalls != 1 || probe.singularCalls != 0 || len(probe.widths) != 1 || probe.widths[0] != len(items) {
		t.Fatalf("batch=%d singular=%d widths=%v", probe.batchCalls, probe.singularCalls, probe.widths)
	}
	for index, decision := range decisions {
		if itemErrors[index] != nil || len(decision.Allowed) != 2 || decision.Revision != "batch" {
			t.Fatalf("decision %d=%+v item_error=%v", index, decision, itemErrors[index])
		}
	}
}

func TestCollaborationAuthorizationCollectionRequiresRealBatch(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, options: ConversationOptions{CollaborationAuthorizer: singularOnlyCollaborationPolicy{}}}})
	items := []conversationCollaborationAuthorizationItem{{operations: []string{"view"}}, {operations: []string{"view"}}}
	if _, _, err := service.collaborationAuthorizationCollection(t.Context(), items, authority); err == nil {
		t.Fatal("multi-resource authorization used a singular fallback")
	}
}

func TestCollaborationAuthorizationCollectionPreservesItemCauseAndRejectsMalformedResults(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	want := errors.New("policy item failed")
	items := []conversationCollaborationAuthorizationItem{{operations: []string{"view"}}, {operations: []string{"view"}}}
	probe := &collaborationAuthorizationBatchProbe{itemErrorAt: 1, itemCause: want}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, options: ConversationOptions{CollaborationAuthorizer: probe}}})
	_, itemErrors, err := service.collaborationAuthorizationCollection(t.Context(), items, authority)
	if err != nil || len(itemErrors) != len(items) || !errors.Is(itemErrors[1], want) {
		t.Fatalf("item errors=%v err=%v", itemErrors, err)
	}
	probe.itemCause, probe.malformed = nil, true
	if _, _, err = service.collaborationAuthorizationCollection(t.Context(), items, authority); err == nil {
		t.Fatal("malformed collaboration authorization batch was accepted")
	}
}

func TestConversationDelegationListUsesOneResourceAuthorizationBatch(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	probe := &collaborationAuthorizationBatchProbe{itemErrorAt: -1}
	repository := &collaborationAuthorizationListRepository{items: make([]sdk.ConversationDelegation, 10)}
	for index := range repository.items {
		repository.items[index] = sdk.ConversationDelegation{
			ID: fmt.Sprintf("delegation-%02d", index), OwnerUserID: authority.UserID, SubjectExited: true, Revision: 1, AgreementRevision: 1,
		}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, options: ConversationOptions{CollaborationAuthorizer: probe}}})
	page, err := service.ConversationDelegations(t.Context(), "", authority)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != len(repository.items) || probe.batchCalls != 1 || probe.singularCalls != 1 || len(probe.widths) != 1 || probe.widths[0] != len(repository.items) {
		t.Fatalf("items=%d batch=%d singular=%d widths=%v", len(page.Items), probe.batchCalls, probe.singularCalls, probe.widths)
	}
}

func TestConversationListUsesOneDelegationReadAndAuthorizationBatch(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	probe := &collaborationAuthorizationBatchProbe{itemErrorAt: -1}
	repository := &collaborationAuthorizationListRepository{items: make([]sdk.ConversationDelegation, 10), conversations: make([]sdk.Conversation, 10)}
	for index := range repository.items {
		id := fmt.Sprintf("delegation-%02d", index)
		repository.items[index] = sdk.ConversationDelegation{ID: id, OwnerUserID: authority.UserID, Revision: 1}
		repository.conversations[index] = sdk.Conversation{ID: fmt.Sprintf("conversation-%02d", index), DelegationID: id, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, options: ConversationOptions{CollaborationAuthorizer: probe}}})
	page, err := service.List(t.Context(), sdk.ConversationQuery{}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != len(repository.conversations) || repository.delegationBatches != 1 || len(repository.delegationBatchLen) != 1 || repository.delegationBatchLen[0] != len(repository.items) || probe.batchCalls != 1 || probe.singularCalls != 0 {
		t.Fatalf("items=%d delegation_batches=%d delegation_widths=%v policy_batch=%d policy_singular=%d", len(page.Items), repository.delegationBatches, repository.delegationBatchLen, probe.batchCalls, probe.singularCalls)
	}
}

func TestConversationTaskListReusesOneDelegationReadAndAuthorizationBatch(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	probe := &collaborationAuthorizationBatchProbe{itemErrorAt: -1}
	repository := &collaborationAuthorizationListRepository{items: make([]sdk.ConversationDelegation, 10), tasks: make([]sdk.ConversationTask, 10)}
	for index := range repository.items {
		delegationID := fmt.Sprintf("delegation-%02d", index)
		taskID := fmt.Sprintf("task-%02d", index)
		conversationID := fmt.Sprintf("execution-%02d", index)
		repository.items[index] = sdk.ConversationDelegation{
			ID: delegationID, OwnerUserID: authority.UserID, TaskID: taskID, ConversationID: conversationID, Status: "accepted", Revision: 1, AgreementRevision: 1,
		}
		repository.tasks[index] = sdk.ConversationTask{
			ID: taskID, DelegationID: delegationID, ExecutionConversationID: conversationID, Status: sdk.ConversationTaskStatusQueued, Goal: "task", AgreementRevision: 1,
		}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, options: ConversationOptions{CollaborationAuthorizer: probe}}})
	page, err := service.ConversationTasks(t.Context(), sdk.ConversationTaskQuery{}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != len(repository.tasks) || repository.delegationBatches != 1 || len(repository.delegationBatchLen) != 1 || repository.delegationBatchLen[0] != len(repository.items) || probe.batchCalls != 1 || probe.singularCalls != 0 {
		t.Fatalf("items=%d delegation_batches=%d delegation_widths=%v policy_batch=%d policy_singular=%d", len(page.Items), repository.delegationBatches, repository.delegationBatchLen, probe.batchCalls, probe.singularCalls)
	}
}
