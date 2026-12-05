package application

import (
	"context"
	"sync"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
)

// conversationMaintenanceRuntime owns non-Run background maintenance. It is
// separate from both ConversationService (the API/domain facade) and the
// shared RunExecutionRuntime (the only Run worker scheduler).
type conversationMaintenanceRuntime struct {
	service      *ConversationService
	lifetime     context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	taskWake     chan struct{}
	followUpWake chan struct{}
}

func newConversationMaintenanceRuntime(parent context.Context, service *ConversationService) *conversationMaintenanceRuntime {
	ctx, cancel := context.WithCancel(parent)
	return &conversationMaintenanceRuntime{
		service: service, lifetime: ctx, cancel: cancel,
		taskWake: make(chan struct{}, 1), followUpWake: make(chan struct{}, 1),
	}
}

func (runtime *conversationMaintenanceRuntime) Start(ports *conversationRepositoryPorts, followUps agentpersistence.ConversationFollowUpEventRepository) {
	if runtime == nil || runtime.service == nil || ports == nil || ports.base == nil {
		return
	}
	if interactions := ports.execution.interactions; interactions != nil {
		runtime.wg.Add(1)
		go runtime.expireConversationInteractions(runtime.lifetime, interactions)
	}
	if runtime.service.model != nil {
		if tasks := ports.tasks.harness; tasks != nil {
			runtime.wg.Add(1)
			go runtime.conversationTaskWorker(runtime.lifetime, tasks)
		}
		if interruptions := ports.core.interruptions; interruptions != nil {
			runtime.wg.Add(1)
			go runtime.watchConversationRunInterruptions(runtime.lifetime, interruptions)
		}
	}
	if runtime.service.options.FollowUpPublisher != nil && followUps != nil {
		runtime.wg.Add(1)
		go runtime.conversationFollowUpWorker(runtime.lifetime, followUps)
	}
}

func (runtime *conversationMaintenanceRuntime) Close() {
	if runtime == nil {
		return
	}
	runtime.cancel()
	runtime.wg.Wait()
}

func (runtime *conversationMaintenanceRuntime) Done() <-chan struct{} {
	if runtime == nil || runtime.lifetime == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return runtime.lifetime.Done()
}

func (runtime *conversationMaintenanceRuntime) Running() bool {
	return runtime != nil && runtime.lifetime != nil && runtime.lifetime.Err() == nil
}

func (runtime *conversationMaintenanceRuntime) SignalTasks() {
	if runtime == nil {
		return
	}
	select {
	case runtime.taskWake <- struct{}{}:
	default:
	}
}

func (runtime *conversationMaintenanceRuntime) SignalFollowUps() {
	if runtime == nil {
		return
	}
	select {
	case runtime.followUpWake <- struct{}{}:
	default:
	}
}
