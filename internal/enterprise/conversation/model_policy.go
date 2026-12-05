package conversation

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
)

// ModelSelectionPolicy is deployment-owned Enterprise policy. It expresses
// only allow/preference/compliance facts; it never owns adapter instances,
// provider credentials, runtime health, or retry behavior.
type ModelSelectionPolicy struct {
	AllowedKeys              []string
	PreferredKeys            []string
	AllowedProviders         []string
	AllowedProtocols         []string
	RequireKnownPrice        bool
	PriceCurrency            string
	MaxInputPricePerMillion  float64
	MaxOutputPricePerMillion float64
}

// CompiledModelSelectionPolicy is immutable startup state. Runtime selection
// receives ordered keys from it and combines those static facts with current
// request capabilities and the Application-owned resource controller.
type CompiledModelSelectionPolicy struct {
	version   string
	allowed   map[string]struct{}
	preferred []string
}

func CompileModelSelectionPolicy(spec ModelSelectionPolicy, controls []ModelControlDescriptor) (*CompiledModelSelectionPolicy, error) {
	allowedKeys, err := normalizedModelPolicyKeys(spec.AllowedKeys, "allowed keys")
	if err != nil {
		return nil, err
	}
	preferred, err := normalizedModelPolicyKeys(spec.PreferredKeys, "preferred keys")
	if err != nil {
		return nil, err
	}
	providers, err := normalizedModelPolicyValues(spec.AllowedProviders, "allowed providers")
	if err != nil {
		return nil, err
	}
	protocols, err := normalizedModelPolicyValues(spec.AllowedProtocols, "allowed protocols")
	if err != nil {
		return nil, err
	}
	spec.PriceCurrency = strings.ToUpper(strings.TrimSpace(spec.PriceCurrency))
	if invalidModelPolicyPrice(spec.MaxInputPricePerMillion) || invalidModelPolicyPrice(spec.MaxOutputPricePerMillion) ||
		(spec.PriceCurrency != "" && len(spec.PriceCurrency) != 3) {
		return nil, fmt.Errorf("invalid Model selection price policy")
	}
	controlsByKey := make(map[string]ModelControlDescriptor, len(controls))
	for _, control := range controls {
		if !control.Valid() {
			return nil, fmt.Errorf("Model selection policy received invalid control descriptor")
		}
		if _, duplicate := controlsByKey[control.Model.Key]; duplicate {
			return nil, fmt.Errorf("Model selection policy received duplicate key %q", control.Model.Key)
		}
		controlsByKey[control.Model.Key] = control
	}
	if len(controlsByKey) == 0 {
		return nil, fmt.Errorf("Model selection policy requires at least one model")
	}
	allowKey := stringSet(allowedKeys)
	allowProvider := stringSet(providers)
	allowProtocol := stringSet(protocols)
	eligible := make(map[string]struct{}, len(controlsByKey))
	for key, control := range controlsByKey {
		if len(allowKey) > 0 {
			if _, ok := allowKey[key]; !ok {
				continue
			}
		}
		if len(allowProvider) > 0 {
			if _, ok := allowProvider[strings.ToLower(control.Model.Identity.Provider)]; !ok {
				continue
			}
		}
		if len(allowProtocol) > 0 {
			if _, ok := allowProtocol[strings.ToLower(control.Model.Identity.Protocol)]; !ok {
				continue
			}
		}
		if !modelPriceComplies(spec, control) {
			continue
		}
		eligible[key] = struct{}{}
	}
	if len(eligible) == 0 {
		return nil, fmt.Errorf("Model selection policy denies every registered model")
	}
	for _, key := range allowedKeys {
		if _, exists := controlsByKey[key]; !exists {
			return nil, fmt.Errorf("Model selection policy allowed key %q is not registered", key)
		}
		if _, ok := eligible[key]; !ok {
			return nil, fmt.Errorf("Model selection policy allowed key %q violates compliance constraints", key)
		}
	}
	for _, key := range preferred {
		if _, ok := eligible[key]; !ok {
			return nil, fmt.Errorf("Model selection policy preferred key %q is not eligible", key)
		}
	}
	canonical := struct {
		Spec      ModelSelectionPolicy `json:"spec"`
		Eligible  []string             `json:"eligible"`
		Preferred []string             `json:"preferred"`
	}{Spec: spec, Eligible: sortedModelPolicyKeys(eligible), Preferred: append([]string(nil), preferred...)}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return nil, fmt.Errorf("encode Model selection policy: %w", err)
	}
	return &CompiledModelSelectionPolicy{version: string(harness.NewDigest(raw)), allowed: eligible, preferred: append([]string(nil), preferred...)}, nil
}

func (policy *CompiledModelSelectionPolicy) Version() string {
	if policy == nil {
		return ""
	}
	return policy.version
}

func (policy *CompiledModelSelectionPolicy) Allows(key string) bool {
	if policy == nil {
		return false
	}
	_, ok := policy.allowed[key]
	return ok
}

// CandidateKeys returns a deterministic pre-Run selection order. With no
// declared preferences it deliberately returns only the fallback key, keeping
// a single-model deployment from acquiring implicit fallback behavior.
func (policy *CompiledModelSelectionPolicy) CandidateKeys(fallback string) []string {
	if policy == nil {
		return nil
	}
	fallback = strings.TrimSpace(fallback)
	if len(policy.preferred) == 0 {
		if policy.Allows(fallback) {
			return []string{fallback}
		}
		return nil
	}
	out := make([]string, 0, len(policy.preferred)+1)
	seen := make(map[string]struct{}, len(policy.preferred)+1)
	for _, key := range append(append([]string(nil), policy.preferred...), fallback) {
		if _, duplicate := seen[key]; duplicate || !policy.Allows(key) {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}

func normalizedModelPolicyValues(values []string, field string) ([]string, error) {
	out := make([]string, len(values))
	seen := make(map[string]struct{}, len(values))
	for index, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || len(value) > 96 {
			return nil, fmt.Errorf("Model selection policy %s contains invalid value %d", field, index)
		}
		if _, duplicate := seen[value]; duplicate {
			return nil, fmt.Errorf("Model selection policy %s contains duplicate %q", field, value)
		}
		seen[value] = struct{}{}
		out[index] = value
	}
	return out, nil
}

func normalizedModelPolicyKeys(values []string, field string) ([]string, error) {
	out := make([]string, len(values))
	seen := make(map[string]struct{}, len(values))
	for index, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || len(value) > 96 {
			return nil, fmt.Errorf("Model selection policy %s contains invalid value %d", field, index)
		}
		if _, duplicate := seen[value]; duplicate {
			return nil, fmt.Errorf("Model selection policy %s contains duplicate %q", field, value)
		}
		seen[value] = struct{}{}
		out[index] = value
	}
	return out, nil
}

func stringSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

func sortedModelPolicyKeys(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func invalidModelPolicyPrice(value float64) bool {
	return value < 0 || math.IsNaN(value) || math.IsInf(value, 0)
}

func modelPriceComplies(spec ModelSelectionPolicy, control ModelControlDescriptor) bool {
	if control.Price == nil {
		return !spec.RequireKnownPrice && spec.PriceCurrency == "" && spec.MaxInputPricePerMillion == 0 && spec.MaxOutputPricePerMillion == 0
	}
	price := control.Price
	if spec.PriceCurrency != "" && !strings.EqualFold(price.Currency, spec.PriceCurrency) {
		return false
	}
	if spec.MaxInputPricePerMillion > 0 && price.InputPerMillion > spec.MaxInputPricePerMillion {
		return false
	}
	return spec.MaxOutputPricePerMillion <= 0 || price.OutputPerMillion <= spec.MaxOutputPricePerMillion
}
