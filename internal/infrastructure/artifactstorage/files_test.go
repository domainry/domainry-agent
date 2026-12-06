package artifactstorage

import (
	"bytes"
	"os"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/artifact"
)

func TestFilesReadArtifactContentsPreservesOrderAndItemErrors(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	storage, err := NewFiles(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	first, second := []byte(`{"kind":"markdown","markdown":"first"}`), []byte(`{"kind":"markdown","markdown":"second"}`)
	firstRef, err := storage.PutArtifactContent(t.Context(), artifact.Hash(first), first, authority)
	if err != nil {
		t.Fatal(err)
	}
	secondRef, err := storage.PutArtifactContent(t.Context(), artifact.Hash(second), second, authority)
	if err != nil {
		t.Fatal(err)
	}
	values, itemErrors, err := storage.ReadArtifactContents(t.Context(), []string{secondRef, "invalid", firstRef}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 3 || len(itemErrors) != 3 || !bytes.Equal(values[0], second) || itemErrors[0] != nil || itemErrors[1] == nil || !bytes.Equal(values[2], first) || itemErrors[2] != nil {
		t.Fatalf("values=%q item_errors=%v", values, itemErrors)
	}
}
