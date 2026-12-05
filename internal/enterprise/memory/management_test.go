package memory

import (
	"context"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type managementClock struct{ now time.Time }

func (clock managementClock) Now() time.Time { return clock.now }

type managementRepositoryProbe struct {
	memoriesCalls int
	memoryCalls   int
	writeCalls    int
	current       agentsdk.ConversationMemory
}

func (probe *managementRepositoryProbe) Memories(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error) {
	probe.memoriesCalls++
	return []agentsdk.ConversationMemory{probe.current}, nil
}

func (probe *managementRepositoryProbe) Memory(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error) {
	probe.memoryCalls++
	return probe.current, nil
}

func (probe *managementRepositoryProbe) WriteMemory(_ context.Context, input agentsdk.ConversationMemoryWrite, _ agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error) {
	probe.writeCalls++
	return agentsdk.ConversationMemory{
		ID: input.ID, Kind: input.Kind, Title: input.Title, Content: input.Content, Enabled: input.Enabled, Status: input.Status,
		Scope: input.Scope, Source: input.Source, Revision: input.ExpectedRevision + 1,
	}, nil
}

func (*managementRepositoryProbe) DeleteMemory(context.Context, string, int64, agentsdk.ConversationAuthority) error {
	return nil
}

func (*managementRepositoryProbe) Get(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	return agentsdk.Conversation{}, nil
}

func (*managementRepositoryProbe) Run(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	return agentsdk.ConversationRun{}, nil
}

func TestManagementUpdateUsesPointReadInsteadOfOwnerCollection(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	probe := &managementRepositoryProbe{current: agentsdk.ConversationMemory{
		ID: "memory-a", Kind: agentsdk.ConversationMemoryKindUserPreference, Enabled: true, Status: agentsdk.AgentMemoryStatusActive,
		Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}, Revision: 7,
		Source: &agentsdk.ConversationMemorySource{Kind: "automatic_candidate", ProviderKey: "conversation", SourceID: "run-a", CapturedAt: now.Add(-time.Hour)},
	}}
	service, err := NewManagementService(probe, managementClock{now: now})
	if err != nil {
		t.Fatal(err)
	}
	written, err := service.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{
		ID: "memory-a", Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Style", Content: "Be concise",
		Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}, ExpectedRevision: 7,
	}, agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if probe.memoryCalls != 1 || probe.memoriesCalls != 0 || probe.writeCalls != 1 {
		t.Fatalf("point=%d collection=%d writes=%d", probe.memoryCalls, probe.memoriesCalls, probe.writeCalls)
	}
	if written.Source == nil || written.Source.Kind != "automatic_candidate" || !written.Source.CapturedAt.Equal(probe.current.Source.CapturedAt) {
		t.Fatalf("automatic source was not preserved by point-read update: %+v", written.Source)
	}
}
