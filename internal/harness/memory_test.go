package harness

import "testing"

func TestMemoryPolicyRequestCanOnlyNarrowSpec(t *testing.T) {
	upper, err := NewMemoryPolicy(MemoryPolicy{
		Enabled: true, Read: true, Write: true, ProviderKeys: []string{"business", "personal"},
		RetrievalMode: MemoryRetrievalHybrid, MaxItems: 16, MaxBytes: 8192,
	})
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := NewMemoryPolicy(MemoryPolicy{
		Enabled: true, Read: true, ProviderKeys: []string{"personal"}, RetrievalMode: MemoryRetrievalLexical,
		RequiredPartition: "project", MaxItems: 8, MaxBytes: 4096,
	})
	if err != nil || !narrow.Narrows(upper) {
		t.Fatalf("valid Memory narrowing rejected: policy=%+v err=%v", narrow, err)
	}
	expanded, err := NewMemoryPolicy(MemoryPolicy{
		Enabled: true, Read: true, ProviderKeys: []string{"unknown"}, RetrievalMode: MemoryRetrievalHybrid, MaxItems: 8, MaxBytes: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if expanded.Narrows(upper) {
		t.Fatal("Run Memory policy expanded the provider capability")
	}
}

func TestMemoryContentPreservesMultilineDataButRejectsControlBytes(t *testing.T) {
	item := MemoryItem{
		ID: "item-1", ProviderKey: "history", Revision: "1", Kind: "conversation_history",
		PartitionKind: "tenant", Title: "History", Content: "user: first line\nassistant:\tsecond line",
		Status: MemoryStatusActive, Confidence: 1,
		Source: MemorySource{ProviderKey: "history", SourceID: "message-1", SourceRevision: "1"},
	}
	if !item.Valid() {
		t.Fatal("valid multiline Memory item was rejected")
	}
	candidate := MemoryCandidate{
		ID: "candidate-1", ProviderKey: "conversation", Kind: "user_preference", PartitionKind: "tenant",
		Title: "Preference", Content: "Prefer concise answers.\nUse tables when useful.", Confidence: 1,
		Source: MemorySource{ProviderKey: "conversation", SourceID: "run-1"},
	}
	if !candidate.Valid() {
		t.Fatal("valid multiline Memory candidate was rejected")
	}
	item.Content = "contains\x00control"
	if item.Valid() {
		t.Fatal("Memory item accepted a forbidden control byte")
	}
}
