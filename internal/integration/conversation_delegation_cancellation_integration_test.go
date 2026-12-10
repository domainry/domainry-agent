package integration_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type allowAllConversationCollaboration struct{}

func (allowAllConversationCollaboration) AuthorizeConversationCollaboration(_ context.Context, in agentsdk.ConversationCollaborationAuthorizationRequest) (agentsdk.ConversationCollaborationAuthorization, error) {
	return agentsdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), in.Operations...), Revision: "allow-all-v1"}, nil
}

type blockingDelegationModelRun struct {
	started, cancelled, release, finished chan struct{}
	cause                                 chan error
	startOnce, cancelOnce, finishOnce     sync.Once
}

type delegationCancellationModel struct {
	generate func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error)
	stream   func(context.Context, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error)
}

func (m *delegationCancellationModel) GenerateConversation(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return m.generate(ctx, in)
}

func (*delegationCancellationModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "test", Protocol: "chat_completions", Model: "delegation-cancellation", Fingerprint: "delegation-cancellation-v1"}
}

func (m *delegationCancellationModel) StreamConversationStep(ctx context.Context, in agentsdk.ConversationStepRequest, _ func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	if m.stream == nil {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected execution model request")
	}
	return m.stream(ctx, in)
}

func newBlockingDelegationModelRun() *blockingDelegationModelRun {
	return &blockingDelegationModelRun{
		started: make(chan struct{}), cancelled: make(chan struct{}),
		release: make(chan struct{}), finished: make(chan struct{}), cause: make(chan error, 1),
	}
}

func (r *blockingDelegationModelRun) generate(ctx context.Context, label string) (agentsdk.ConversationModelResult, error) {
	r.startOnce.Do(func() { close(r.started) })
	select {
	case <-ctx.Done():
		r.cancelOnce.Do(func() {
			r.cause <- context.Cause(ctx)
			close(r.cancelled)
		})
		return agentsdk.ConversationModelResult{}, ctx.Err()
	case <-r.release:
		r.finishOnce.Do(func() { close(r.finished) })
		return agentsdk.ConversationModelResult{Content: label + " completed", Model: "delegation-cancellation-fixture"}, nil
	}
}

func newDelegationCancellationModel(runs map[string]*blockingDelegationModelRun) *delegationCancellationModel {
	markers := make([]string, 0, len(runs))
	for marker := range runs {
		markers = append(markers, marker)
	}
	sort.Strings(markers)
	route := func(ctx context.Context, content string) (agentsdk.ConversationModelResult, error) {
		for _, marker := range markers {
			if strings.Contains(content, marker) {
				label := strings.ToLower(strings.TrimPrefix(marker, "CTX-CANCEL-"))
				return runs[marker].generate(ctx, label)
			}
		}
		return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected model request: %q", content)
	}
	return &delegationCancellationModel{
		generate: func(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
			content := ""
			for _, message := range in.Messages {
				content += "\n" + message.Content
			}
			return route(ctx, content)
		},
		stream: func(ctx context.Context, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
			content := ""
			for _, message := range in.Messages {
				content += "\n" + message.Content
			}
			result, err := route(ctx, content)
			return agentsdk.ConversationStepResult{
				Message:      agentsdk.ConversationStepMessage{Role: "assistant", Content: result.Content},
				FinishReason: "stop", Model: result.Model,
			}, err
		},
	}
}

func TestDelegationCancellationImmediatelyCancelsActiveDescendantsOnly(t *testing.T) {
	parent := newBlockingDelegationModelRun()
	child := newBlockingDelegationModelRun()
	independent := newBlockingDelegationModelRun()
	defer func() {
		for _, run := range []*blockingDelegationModelRun{parent, child, independent} {
			select {
			case <-run.release:
			default:
				close(run.release)
			}
		}
	}()

	model := newDelegationCancellationModel(map[string]*blockingDelegationModelRun{
		"CTX-CANCEL-PARENT": parent, "CTX-CANCEL-CHILD": child, "CTX-CANCEL-INDEPENDENT": independent,
	})
	options := conversationOptions()
	options.ContextBytes = 64 * 1024
	options.MaxInputBytes = 16 * 1024
	options.Workers = 3
	options.MaxRunningPerUser = 3
	options.MaxRunningPerTenant = 3
	// A 30 second lease means the first heartbeat is about 10 seconds away.
	// The sub-second assertions below therefore prove local context cancellation,
	// rather than eventually observing the durable cancellation through a lease.
	options.Lease = 30 * time.Second
	options.CancellationPoll = 15 * time.Second
	options.RunTimeout = 15 * time.Second
	options.CollaborationAuthorizer = allowAllConversationCollaboration{}
	toolHost := &executionHost{allowed: true}
	options.ToolHost = toolHost
	options.SourceAuthorizationBatcher = toolHost
	options.ToolDefinitions = registeredConversationToolDefinitions(t, toolHost)
	service, err := conversationassembly.NewService(t.Context(), conversationRepository(t), model, conversationAuthority().RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	authority := conversationAuthority()
	parentAgent := createDelegationCancellationAgent(t, service, authority, "parent")
	childAgent := createDelegationCancellationAgent(t, service, authority, "child")
	independentAgent := createDelegationCancellationAgent(t, service, authority, "independent")
	source, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "delegation-cancel-source"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	parentDelegation := createBlockingDelegation(t, service, authority, source.ID, parentAgent.ID, "CTX-CANCEL-PARENT", "parent")
	createBlockingDelegation(t, service, authority, parentDelegation.ConversationID, childAgent.ID, "CTX-CANCEL-CHILD", "child")
	createBlockingDelegation(t, service, authority, source.ID, independentAgent.ID, "CTX-CANCEL-INDEPENDENT", "independent")

	for label, started := range map[string]<-chan struct{}{
		"parent": parent.started, "child": child.started, "independent": independent.started,
	} {
		awaitDelegationCancellationSignal(t, started, 5*time.Second, label+" model start")
	}

	current, err := service.ConversationDelegation(t.Context(), parentDelegation.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := service.UpdateConversationDelegation(t.Context(), current.ID, agentsdk.ConversationDelegationUpdate{
		ClientID: "cancel-parent-tree", ExpectedRevision: current.Revision,
		Action: "cancel", Reason: "Cancel the complete dependent delegation tree",
	}, authority)
	if err != nil || cancelled.Status != "cancelled" {
		t.Fatalf("cancel result=%+v err=%v", cancelled.ConversationDelegation, err)
	}

	for label, signal := range map[string]<-chan struct{}{"parent": parent.cancelled, "child": child.cancelled} {
		awaitDelegationCancellationSignal(t, signal, 500*time.Millisecond, label+" provider context cancellation")
	}
	for label, run := range map[string]*blockingDelegationModelRun{"parent": parent, "child": child} {
		if cause := <-run.cause; cause == nil || cause.Error() != "conversation delegation cancelled" {
			t.Fatalf("%s cancellation cause=%v", label, cause)
		}
	}
	select {
	case <-independent.cancelled:
		t.Fatal("independent delegation provider context was cancelled")
	case <-time.After(250 * time.Millisecond):
	}
	close(independent.release)
	awaitDelegationCancellationSignal(t, independent.finished, time.Second, "independent provider completion")
}

func TestDelegationCancellationWatcherInterruptsRemoteServiceDescendants(t *testing.T) {
	parent := newBlockingDelegationModelRun()
	child := newBlockingDelegationModelRun()
	defer func() {
		for _, run := range []*blockingDelegationModelRun{parent, child} {
			select {
			case <-run.release:
			default:
				close(run.release)
			}
		}
	}()

	model := newDelegationCancellationModel(map[string]*blockingDelegationModelRun{
		"CTX-CANCEL-REMOTE-PARENT": parent, "CTX-CANCEL-REMOTE-CHILD": child,
	})
	repository := conversationRepository(t)
	workerOptions := conversationOptions()
	workerOptions.ContextBytes = 64 * 1024
	workerOptions.MaxInputBytes = 16 * 1024
	workerOptions.Workers = 2
	workerOptions.MaxRunningPerUser = 2
	workerOptions.MaxRunningPerTenant = 2
	workerOptions.Lease = 30 * time.Second
	workerOptions.CancellationPoll = 50 * time.Millisecond
	workerOptions.RunTimeout = 15 * time.Second
	workerOptions.CollaborationAuthorizer = allowAllConversationCollaboration{}
	workerToolHost := &executionHost{allowed: true}
	workerOptions.ToolHost = workerToolHost
	workerOptions.SourceAuthorizationBatcher = workerToolHost
	workerOptions.ToolDefinitions = registeredConversationToolDefinitions(t, workerToolHost)
	worker, err := conversationassembly.NewService(t.Context(), repository, model, conversationAuthority().RuntimeID, workerOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()

	authority := conversationAuthority()
	parentAgent := createDelegationCancellationAgent(t, worker, authority, "remote-parent")
	childAgent := createDelegationCancellationAgent(t, worker, authority, "remote-child")
	source, err := worker.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "remote-delegation-cancel-source"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	parentDelegation := createBlockingDelegation(t, worker, authority, source.ID, parentAgent.ID, "CTX-CANCEL-REMOTE-PARENT", "remote-parent")
	createBlockingDelegation(t, worker, authority, parentDelegation.ConversationID, childAgent.ID, "CTX-CANCEL-REMOTE-CHILD", "remote-child")
	awaitDelegationCancellationSignal(t, parent.started, 5*time.Second, "remote parent model start")
	awaitDelegationCancellationSignal(t, child.started, 5*time.Second, "remote child model start")

	// This service has no model and therefore owns no active run contexts. Its
	// durable cancellation must be observed by the separate worker service.
	managerOptions := workerOptions
	managerOptions.ToolHost = nil
	managerOptions.ToolDefinitions = nil
	manager, err := conversationassembly.NewService(t.Context(), repository, nil, authority.RuntimeID, managerOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	current, err := manager.ConversationDelegation(t.Context(), parentDelegation.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := manager.UpdateConversationDelegation(t.Context(), current.ID, agentsdk.ConversationDelegationUpdate{
		ClientID: "cancel-remote-parent-tree", ExpectedRevision: current.Revision,
		Action: "cancel", Reason: "Cancel work executing in another service instance",
	}, authority)
	if err != nil || cancelled.Status != "cancelled" {
		t.Fatalf("remote cancel result=%+v err=%v", cancelled.ConversationDelegation, err)
	}
	for label, signal := range map[string]<-chan struct{}{"parent": parent.cancelled, "child": child.cancelled} {
		awaitDelegationCancellationSignal(t, signal, 500*time.Millisecond, "remote "+label+" provider context cancellation")
	}
	for label, run := range map[string]*blockingDelegationModelRun{"parent": parent, "child": child} {
		if cause := <-run.cause; cause == nil || cause.Error() != "conversation run interrupted" {
			t.Fatalf("remote %s cancellation cause=%v", label, cause)
		}
	}
}

func createDelegationCancellationAgent(t *testing.T, service *application.ConversationService, authority agentsdk.ConversationAuthority, key string) agentsdk.ConversationAgent {
	t.Helper()
	out, err := service.WriteConversationAgent(t.Context(), "", agentsdk.ConversationAgentWrite{
		ClientID: "delegation-cancel-agent-" + key,
		Name:     "Cancellation " + key, Instructions: "Execute the " + key + " cancellation fixture.",
		ModelKey: "default", Enabled: true, MaxConcurrent: 3,
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func createBlockingDelegation(t *testing.T, service agentsdk.ConversationCollaborationService, authority agentsdk.ConversationAuthority, conversationID, agentID, marker, clientID string) agentsdk.ConversationDelegationDetail {
	t.Helper()
	out, err := service.CreateConversationDelegation(t.Context(), agentsdk.ConversationDelegationCreate{
		ClientID: clientID, ConversationID: conversationID, AgentID: agentID,
		Purpose: "Exercise durable delegation cancellation",
		Brief: agentsdk.ConversationTaskBrief{
			Version: 1, Goal: marker, Deliverable: marker + " result",
			CompletionConditions: []string{"Return after the fixture releases the provider."}, ExplicitFields: []string{},
		},
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func awaitDelegationCancellationSignal(t *testing.T, signal <-chan struct{}, timeout time.Duration, label string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(timeout):
		t.Fatalf("timeout waiting for %s", label)
	}
}
