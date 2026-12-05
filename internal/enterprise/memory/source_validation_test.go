package memory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type sourceBatchReaderFunc func(context.Context, []SourceQuery) ([]SourceResult, error)

func (read sourceBatchReaderFunc) ConversationMemorySources(ctx context.Context, queries []SourceQuery) ([]SourceResult, error) {
	return read(ctx, queries)
}

type derivedSourceReaderProbe struct {
	sourceCalls  int
	derivedCalls int
}

func (reader *derivedSourceReaderProbe) ConversationMemorySources(_ context.Context, queries []SourceQuery) ([]SourceResult, error) {
	reader.sourceCalls++
	return []SourceResult{{Query: queries[0], Memory: &agentsdk.ConversationMemory{
		ID: "memory-derived", Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Revision: 1,
		Source: &agentsdk.ConversationMemorySource{Kind: "automatic_candidate", TaskID: "task-1", RunID: "task-1"},
	}}}, nil
}

func (reader *derivedSourceReaderProbe) ConversationMemoryDerivedSources(_ context.Context, _ agentsdk.ConversationAuthority, queries []SourceLineage) ([]DerivedSourceResult, error) {
	reader.derivedCalls++
	return []DerivedSourceResult{{Query: queries[0]}}, nil
}

type providerSourceOwnerProbe struct {
	key   string
	calls int
	items []agentsdk.MemoryContextItem
	err   error
}

func (owner *providerSourceOwnerProbe) MemoryContextProviderKey() string { return owner.key }

func (owner *providerSourceOwnerProbe) ValidateMemoryContextSources(_ context.Context, items []agentsdk.MemoryContextItem, _ agentsdk.ConversationAuthority, _ time.Time) error {
	owner.calls++
	owner.items = append([]agentsdk.MemoryContextItem(nil), items...)
	return owner.err
}

func TestValidateSnapshotSourcesReturnsDerivedLineageAndRejectsRevocation(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	snapshot := &agentsdk.MemoryContextSnapshot{Items: []agentsdk.MemoryContextItem{{
		ID: "memory-1", ProviderKey: agentsdk.AgentMemoryProviderPersonal, Revision: "3",
		Source: agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderPersonal, SourceID: "memory-1", SourceRevision: "3"},
	}}}
	status := agentsdk.AgentMemoryStatusActive
	reader := sourceBatchReaderFunc(func(_ context.Context, queries []SourceQuery) ([]SourceResult, error) {
		return []SourceResult{{Query: queries[0], Memory: &agentsdk.ConversationMemory{
			ID: "memory-1", Enabled: true, Status: status, Revision: 3,
			Source: &agentsdk.ConversationMemorySource{Kind: "automatic_candidate", ConversationID: "conversation-1", RunID: "run-1"},
		}}}, nil
	})
	lineages, err := ValidateSnapshotSources(t.Context(), reader, authority, snapshot, now)
	if err != nil || len(lineages) != 1 || lineages[0].ConversationID != "conversation-1" || lineages[0].RunID != "run-1" {
		t.Fatalf("lineages=%+v err=%v", lineages, err)
	}
	status = agentsdk.AgentMemoryStatusRetracted
	if _, err = ValidateSnapshotSources(t.Context(), reader, authority, snapshot, now); !errors.Is(err, ErrSourceRevoked) {
		t.Fatalf("revoked Memory source was accepted: %v", err)
	}
}

func TestValidateSnapshotSourcesBindsHistoryMessageIdentity(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	snapshot := &agentsdk.MemoryContextSnapshot{Items: []agentsdk.MemoryContextItem{{
		ID: "history-1", ProviderKey: agentsdk.AgentMemoryProviderHistory, Revision: "7",
		Source: agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderHistory, SourceID: "message-1", SourceRevision: "7", URI: "conversation://conversation-1/messages/message-1"},
	}}}
	reader := sourceBatchReaderFunc(func(_ context.Context, queries []SourceQuery) ([]SourceResult, error) {
		return []SourceResult{{Query: queries[0], Message: &agentsdk.ConversationMessage{
			ID: "message-1", ConversationID: "conversation-1", RunID: "run-1", Seq: 7, Role: "assistant",
		}}}, nil
	})
	lineages, err := ValidateSnapshotSources(t.Context(), reader, authority, snapshot, time.Now().UTC())
	if err != nil || len(lineages) != 1 || lineages[0] != (SourceLineage{ConversationID: "conversation-1", RunID: "run-1"}) {
		t.Fatalf("lineages=%+v err=%v", lineages, err)
	}
	snapshot.Items[0].Source.URI = "conversation://other/messages/message-1"
	if _, err = ValidateSnapshotSources(t.Context(), reader, authority, snapshot, time.Now().UTC()); !errors.Is(err, ErrSourceRevoked) {
		t.Fatalf("forged History source identity was accepted: %v", err)
	}
}

func TestValidateSnapshotSourcesBatchesExternalItemsByBusinessOwner(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	snapshot := &agentsdk.MemoryContextSnapshot{Items: []agentsdk.MemoryContextItem{
		{ID: "project-1", ProviderKey: "project", Revision: "3", Source: agentsdk.AgentMemorySource{ProviderKey: "project", SourceID: "record-1", SourceRevision: "3"}},
		{ID: "project-2", ProviderKey: "project", Revision: "7", Source: agentsdk.AgentMemorySource{ProviderKey: "project", SourceID: "record-2", SourceRevision: "7"}},
	}}
	owner := &providerSourceOwnerProbe{key: "project"}
	lineages, err := ValidateSnapshotSourcesWithOwners(t.Context(), nil, []ProviderSourceOwner{owner}, authority, snapshot, now)
	if err != nil || len(lineages) != 0 || owner.calls != 1 || len(owner.items) != 2 {
		t.Fatalf("lineages=%+v calls=%d items=%+v err=%v", lineages, owner.calls, owner.items, err)
	}
	owner.err = errors.New("project record authorization revoked")
	if _, err = ValidateSnapshotSourcesWithOwners(t.Context(), nil, []ProviderSourceOwner{owner}, authority, snapshot, now); !errors.Is(err, ErrSourceRevoked) || !strings.Contains(err.Error(), "project record authorization revoked") {
		t.Fatalf("external owner revocation lost its cause: %v", err)
	}
}

func TestValidateSnapshotSourcesBatchesDerivedEnterpriseLineage(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	snapshot := &agentsdk.MemoryContextSnapshot{Items: []agentsdk.MemoryContextItem{{
		ID: "memory-derived", ProviderKey: agentsdk.AgentMemoryProviderPersonal, Revision: "1",
		Source: agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderPersonal, SourceID: "memory-derived", SourceRevision: "1"},
	}}}
	reader := &derivedSourceReaderProbe{}
	lineages, err := ValidateSnapshotSources(t.Context(), reader, authority, snapshot, time.Now().UTC())
	if err != nil || len(lineages) != 0 || reader.sourceCalls != 1 || reader.derivedCalls != 1 {
		t.Fatalf("lineages=%+v source calls=%d derived calls=%d err=%v", lineages, reader.sourceCalls, reader.derivedCalls, err)
	}
}
