package conversation

import (
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type toolEffectAdapterFixture struct{ key string }

func (fixture toolEffectAdapterFixture) Compile(harness.EffectID, string, agentsdk.ConversationToolRequest) (harness.EffectRequest, error) {
	return harness.EffectRequest{}, errors.New(fixture.key)
}
func (fixture toolEffectAdapterFixture) DecodeRequest(harness.EffectRequest) (agentsdk.ConversationToolRequest, error) {
	return agentsdk.ConversationToolRequest{}, errors.New(fixture.key)
}
func (fixture toolEffectAdapterFixture) DecodeResult(harnessports.EffectResult) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, errors.New(fixture.key)
}

func TestToolEffectAdapterRegistryUsesImmutableRegistrationData(t *testing.T) {
	fallback := toolEffectAdapterFixture{key: "fallback"}
	override := toolEffectAdapterFixture{key: "override"}
	registrations := []ToolEffectAdapterRegistration{{ToolKey: "code", Adapter: override}}
	registry, err := NewToolEffectAdapterRegistry(fallback, registrations...)
	if err != nil {
		t.Fatal(err)
	}
	registrations[0] = ToolEffectAdapterRegistration{ToolKey: "changed", Adapter: fallback}
	resolved, err := registry.Resolve("code")
	if err != nil || resolved.(toolEffectAdapterFixture).key != "override" {
		t.Fatalf("override resolution=%T err=%v", resolved, err)
	}
	resolved, err = registry.Resolve("ordinary")
	if err != nil || resolved.(toolEffectAdapterFixture).key != "fallback" {
		t.Fatalf("fallback resolution=%T err=%v", resolved, err)
	}
	if _, err = NewToolEffectAdapterRegistry(fallback,
		ToolEffectAdapterRegistration{ToolKey: "duplicate", Adapter: override},
		ToolEffectAdapterRegistration{ToolKey: "duplicate", Adapter: fallback},
	); err == nil {
		t.Fatal("duplicate Tool Effect adapter registration was accepted")
	}
}
