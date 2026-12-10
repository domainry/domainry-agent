package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/application"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
)

type cancelledEffectHost struct {
	*executionHost
	started, stopped, release chan struct{}
	cause                     chan error
	unknown                   bool
	batchInvokes              int
}

type delayedCancellationStore struct {
	*agentstore.ConversationStore
	committed, release chan struct{}
	committedOnce      sync.Once
}

func (s *delayedCancellationStore) Cancel(ctx context.Context, id, run string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	out, err := s.ConversationStore.Cancel(ctx, id, run, a)
	if err != nil {
		return out, err
	}
	s.committedOnce.Do(func() { close(s.committed) })
	select {
	case <-s.release:
	case <-ctx.Done():
		return out, ctx.Err()
	}
	return out, err
}

func TestConversationCancellationCannotBeResumedWhileTheCancelResponseIsDelayed(t *testing.T) {
	repo := &delayedCancellationStore{ConversationStore: conversationRepository(t), committed: make(chan struct{}), release: make(chan struct{})}
	first := make(chan struct{})
	var calls atomic.Int32
	model := conversationModelFunc(func(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		if calls.Add(1) == 1 {
			close(first)
			<-ctx.Done()
			return agentsdk.ConversationModelResult{}, ctx.Err()
		}
		return agentsdk.ConversationModelResult{Content: "unexpected restarted attempt"}, nil
	})
	options := conversationOptions()
	options.Workers = 2
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	defer func() { release.Do(func() { close(repo.release) }); service.Close() }()
	a := conversationAuthority()
	c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "cancel-resume-race"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "resume me"}, a)
	if err != nil {
		t.Fatal(err)
	}
	awaitCancellationSignal(t, first, "first model attempt")
	response := make(chan error, 1)
	go func() { _, err := service.Cancel(t.Context(), c.ID, run.ID, a); response <- err }()
	awaitCancellationSignal(t, repo.committed, "cancellation committed before API returns")
	if _, err = service.Resume(t.Context(), c.ID, run.ID, a); err == nil {
		t.Fatal("cancelled Run resumed while the Cancel response was delayed")
	} else {
		var coded *agentsdk.Error
		if !errors.As(err, &coded) || coded.Code != "agent.conversation.terminal_run_immutable" {
			t.Fatalf("unexpected resume error: %v", err)
		}
	}
	release.Do(func() { close(repo.release) })
	select {
	case err = <-response:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel API did not return")
	}
	final := waitConversation(t, service, c.ID, run.ID)
	if final.Status != "cancelled" || final.Attempt != 1 || calls.Load() != 1 {
		t.Fatal("cancelled Run was restarted", final, calls.Load())
	}
}

func (h *cancelledEffectHost) InvokeConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	result, err := h.executionHost.InvokeConversationTool(ctx, in)
	if err != nil || in.Call.ID != "second" {
		return result, err
	}
	close(h.started) // External commit happened; its receipt has not arrived yet.
	<-ctx.Done()
	h.cause <- context.Cause(ctx)
	close(h.stopped)
	<-h.release // Simulate a definitive response racing transport cancellation.
	if h.unknown {
		return agentsdk.ConversationToolResult{}, ctx.Err()
	}
	return result, nil
}

func (h *cancelledEffectHost) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	itemErrors := make([]error, len(requests))
	for index, request := range requests {
		h.authorizes++
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: h.allowed && request.Authority.UserID == conversationAuthority().UserID, Revision: "authorization-1"}
	}
	return authorizations, itemErrors, nil
}

func (h *cancelledEffectHost) InvokeConversationTools(ctx context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	results := make([]agentsdk.ConversationToolResult, len(requests))
	h.mu.Lock()
	h.batchInvokes++
	for index, request := range requests {
		h.invokes++
		h.keys = append(h.keys, request.IdempotencyKey)
		results[index] = agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"id":"created-id"}`), ResourceID: "created-id"}
	}
	h.mu.Unlock()
	close(h.started) // The collection request crossed its external commit point.
	<-ctx.Done()
	h.cause <- context.Cause(ctx)
	close(h.stopped)
	<-h.release // Simulate a definitive collection response racing cancellation.
	if h.unknown {
		return nil, nil, ctx.Err()
	}
	return results, make([]error, len(requests)), nil
}

func awaitCancellationSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for %s", name)
	}
}

func TestConversationCancellationPreservesLateEffectsAndReconcilesUnknown(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknown=%v", unknown), func(t *testing.T) {
			repo := conversationRepository(t)
			host := &cancelledEffectHost{executionHost: &executionHost{allowed: true}, started: make(chan struct{}), stopped: make(chan struct{}), release: make(chan struct{}), cause: make(chan error, 1), unknown: unknown}
			var release sync.Once
			var modelCalls atomic.Int32
			model := &executionModel{step: func(n int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
				modelCalls.Add(1)
				if n > 1 {
					return (&executionModel{}).answerResult(), nil
				}
				var calls []agentsdk.ConversationToolCall
				for _, id := range []string{"first", "second", "third"} {
					calls = append(calls, agentsdk.ConversationToolCall{ID: id, Name: "create_item", Arguments: `{"title":"` + id + `"}`})
				}
				return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: calls}, FinishReason: "tool_calls"}, nil
			}}
			options := application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host), Poll: 5 * time.Millisecond, Lease: 300 * time.Millisecond}
			service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { release.Do(func() { close(host.release) }); service.Close() }()
			a := conversationAuthority()
			c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "cancel-effects"}, a)
			if err != nil {
				t.Fatal(err)
			}
			run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "effects", Message: "three writes"}, a)
			if err != nil {
				t.Fatal(err)
			}
			awaitCancellationSignal(t, host.started, "batched external commit")
			type cancellationResponse struct {
				run agentsdk.ConversationRun
				err error
			}
			cancelled := make(chan cancellationResponse, 1)
			go func() {
				stopped, cancelErr := service.Cancel(t.Context(), c.ID, run.ID, a)
				cancelled <- cancellationResponse{run: stopped, err: cancelErr}
			}()
			awaitCancellationSignal(t, host.stopped, "tool request cancellation")
			if cause := <-host.cause; cause == nil || cause.Error() != "conversation run cancelled" {
				t.Fatalf("tool cancellation cause=%v", cause)
			}
			release.Do(func() { close(host.release) })
			select {
			case response := <-cancelled:
				if response.err != nil || response.run.Status != "cancelled" {
					t.Fatal(response.run, response.err)
				}
				run = response.run
			case <-time.After(5 * time.Second):
				t.Fatal("cancellation did not settle the late collection receipt")
			}
			want := "completed"
			if unknown {
				want = "uncertain"
			}
			if run.Steps[0].Calls[0].Status != want || run.Steps[0].Calls[1].Status != want || run.Steps[0].Calls[2].Status != want || modelCalls.Load() != 1 {
				t.Fatalf("late status=%+v models=%d", run.Steps, modelCalls.Load())
			}
			host.mu.Lock()
			invokes, batchInvokes := host.invokes, host.batchInvokes
			host.mu.Unlock()
			if invokes != 3 || batchInvokes != 1 {
				t.Fatalf("collection call count changed: logical=%d batch=%d", invokes, batchInvokes)
			}
			messages, err := service.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{}, a)
			if err != nil || len(messages.Items) != 1 {
				t.Fatal("cancelled assistant reply saved", messages, err)
			}
			service.Close()
			service, err = conversationassembly.NewService(t.Context(), repo, model, a.RuntimeID, options)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = service.Resume(t.Context(), c.ID, run.ID, a); err == nil {
				t.Fatal("cancelled Run resumed")
			} else {
				var coded *agentsdk.Error
				if !errors.As(err, &coded) || coded.Code != "agent.conversation.terminal_run_immutable" {
					t.Fatalf("unexpected resume error: %v", err)
				}
			}
			final, readErr := service.Run(t.Context(), c.ID, run.ID, a)
			if readErr != nil || final.Status != "cancelled" {
				t.Fatal("cancelled Run changed after restart", final, readErr)
			}
			host.mu.Lock()
			invokes, reconciles, batchInvokes := host.invokes, host.reconciles, host.batchInvokes
			host.mu.Unlock()
			if invokes != 3 || batchInvokes != 1 || reconciles != 0 || modelCalls.Load() != 1 {
				t.Fatalf("cancelled Run executed more work: invokes=%d batches=%d reconciles=%d models=%d", invokes, batchInvokes, reconciles, modelCalls.Load())
			}
			t.Logf("cancel/reopen immutable: late=%s effects=%d reconciles=%d model=%d", want, invokes, reconciles, modelCalls.Load())
		})
	}
}
