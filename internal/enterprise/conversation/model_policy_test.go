package conversation

import (
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func modelPolicyControl(key, provider, protocol string, price *agentsdk.ConversationModelPrice) ModelControlDescriptor {
	control := modelControlFixture(agentsdk.ConversationModelDescriptor{
		Key:      key,
		Identity: agentsdk.ConversationModelIdentity{Provider: provider, Protocol: protocol, Model: key, Fingerprint: key + "-v1"},
	})
	control.Price = price
	return control
}

func TestModelSelectionPolicyCompilesAllowPreferenceAndPriceConstraints(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	cheap := agentsdk.ConversationModelPrice{Currency: "CNY", InputPerMillion: 2, OutputPerMillion: 4, Basis: "fixture", UpdatedAt: now}
	expensive := agentsdk.ConversationModelPrice{Currency: "CNY", InputPerMillion: 20, OutputPerMillion: 40, Basis: "fixture", UpdatedAt: now}
	controls := []ModelControlDescriptor{
		modelPolicyControl("default", "trusted", "responses", &cheap),
		modelPolicyControl("reasoner", "trusted", "responses", &cheap),
		modelPolicyControl("expensive", "trusted", "responses", &expensive),
	}
	policy, err := CompileModelSelectionPolicy(ModelSelectionPolicy{
		AllowedKeys: []string{"default", "reasoner"}, PreferredKeys: []string{"reasoner"},
		AllowedProviders: []string{"trusted"}, AllowedProtocols: []string{"responses"},
		RequireKnownPrice: true, PriceCurrency: "cny", MaxInputPricePerMillion: 3, MaxOutputPricePerMillion: 5,
	}, controls)
	if err != nil {
		t.Fatal(err)
	}
	keys := policy.CandidateKeys("default")
	if policy.Version() == "" || len(keys) != 2 || keys[0] != "reasoner" || keys[1] != "default" || policy.Allows("expensive") {
		t.Fatalf("compiled policy version=%q candidates=%v", policy.Version(), keys)
	}
	keys[0] = "changed"
	if policy.CandidateKeys("default")[0] != "reasoner" {
		t.Fatal("caller mutated compiled policy order")
	}
}

func TestModelSelectionPolicyRejectsUnknownAndNonCompliantDeclarations(t *testing.T) {
	control := modelPolicyControl("default", "trusted", "responses", nil)
	for name, spec := range map[string]ModelSelectionPolicy{
		"unknown allowed":      {AllowedKeys: []string{"missing"}},
		"unknown preference":   {PreferredKeys: []string{"missing"}},
		"price evidence":       {AllowedKeys: []string{"default"}, RequireKnownPrice: true},
		"duplicate preference": {PreferredKeys: []string{"default", "default"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := CompileModelSelectionPolicy(spec, []ModelControlDescriptor{control}); err == nil {
				t.Fatal("invalid Model policy compiled")
			}
		})
	}
}
