package application

import (
	"context"
	"sync"

	sdk "github.com/domainry/domainry-agent-sdk"
)

type conversationCollaborationAuthorizationCacheKey struct{}

type conversationCollaborationAuthorizationQuery struct {
	delegationID string
	operation    string
	authority    sdk.ConversationAuthority
}

type conversationCollaborationAuthorizationEntry struct {
	ready chan struct{}
	err   error
}

// conversationCollaborationAuthorizationCache keeps one policy snapshot per
// source-read boundary. The ready channel also coalesces concurrent checks for
// the same delegation instead of issuing duplicate repository and policy I/O.
type conversationCollaborationAuthorizationCache struct {
	mu      sync.Mutex
	entries map[conversationCollaborationAuthorizationQuery]*conversationCollaborationAuthorizationEntry
}

func withConversationCollaborationAuthorizationCache(ctx context.Context) context.Context {
	if current, _ := ctx.Value(conversationCollaborationAuthorizationCacheKey{}).(*conversationCollaborationAuthorizationCache); current != nil {
		return ctx
	}
	return context.WithValue(ctx, conversationCollaborationAuthorizationCacheKey{}, &conversationCollaborationAuthorizationCache{
		entries: make(map[conversationCollaborationAuthorizationQuery]*conversationCollaborationAuthorizationEntry),
	})
}

func (cache *conversationCollaborationAuthorizationCache) authorize(ctx context.Context, query conversationCollaborationAuthorizationQuery, load func() error) error {
	cache.mu.Lock()
	if entry := cache.entries[query]; entry != nil {
		cache.mu.Unlock()
		select {
		case <-entry.ready:
			return entry.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	entry := &conversationCollaborationAuthorizationEntry{ready: make(chan struct{})}
	cache.entries[query] = entry
	cache.mu.Unlock()

	entry.err = load()
	cache.mu.Lock()
	close(entry.ready)
	cache.mu.Unlock()
	return entry.err
}
