package application

import (
	"testing"
	"time"
)

func TestConversationRunSignalWakesEverySubscriberAndCleansRegistration(t *testing.T) {
	service := &ConversationService{}
	first, unsubscribeFirst := service.subscribeConversationRun("run-one")
	second, unsubscribeSecond := service.subscribeConversationRun("run-one")

	service.signalConversationRun("run-one")

	for index, changed := range []<-chan struct{}{first, second} {
		select {
		case <-changed:
		case <-time.After(time.Second):
			t.Fatalf("subscriber %d was not woken", index+1)
		}
	}
	unsubscribeFirst()
	unsubscribeSecond()
	service.runWaitersMu.Lock()
	defer service.runWaitersMu.Unlock()
	if len(service.runWaiters.byRunID) != 0 {
		t.Fatalf("run waiters leaked: %#v", service.runWaiters.byRunID)
	}
}

func TestConversationRunUnsubscribeDoesNotWakeOrRemovePeer(t *testing.T) {
	service := &ConversationService{}
	removed, unsubscribeRemoved := service.subscribeConversationRun("run-one")
	peer, unsubscribePeer := service.subscribeConversationRun("run-one")
	unsubscribeRemoved()

	select {
	case <-removed:
		t.Fatal("unsubscribed channel was closed")
	default:
	}
	service.signalConversationRun("run-one")
	select {
	case <-peer:
	case <-time.After(time.Second):
		t.Fatal("remaining subscriber was not woken")
	}
	unsubscribePeer()
}
