package releasegovernance

import (
	"fmt"
	"sort"
	"strings"
)

// ChangeDigestSet is the immutable identity of behavior covered by release
// evaluation. It lives in release governance so the Continuous Gate and the
// final Manifest use one value object instead of duplicating six digest fields
// with different validation rules.
type ChangeDigestSet struct {
	HarnessSpecDigest   string   `json:"harness_spec_digest"`
	ModelConfigDigest   string   `json:"model_config_digest"`
	PromptDigest        string   `json:"prompt_digest"`
	ToolCatalogDigest   string   `json:"tool_catalog_digest"`
	PolicyDigest        string   `json:"policy_digest"`
	ContextMemoryDigest string   `json:"context_memory_digest"`
	ChangedComponents   []string `json:"changed_components"`
}

func (set ChangeDigestSet) Validate() error {
	for _, field := range []struct{ name, digest string }{
		{"HarnessSpec", set.HarnessSpecDigest},
		{"Model config", set.ModelConfigDigest},
		{"Prompt", set.PromptDigest},
		{"Tool catalog", set.ToolCatalogDigest},
		{"Policy", set.PolicyDigest},
		{"Context/Memory", set.ContextMemoryDigest},
	} {
		if !validDigest(field.digest) {
			return fmt.Errorf("%s digest is invalid", field.name)
		}
	}
	if len(set.ChangedComponents) == 0 {
		return fmt.Errorf("at least one changed evaluation component is required")
	}
	seen := make(map[string]bool, len(set.ChangedComponents))
	for _, component := range set.ChangedComponents {
		normalized := strings.TrimSpace(component)
		if normalized != component || !validChangeComponent(component) || seen[component] {
			return fmt.Errorf("changed evaluation component %q is invalid", component)
		}
		seen[component] = true
	}
	return nil
}

func validChangeComponent(component string) bool {
	switch component {
	case "harness_spec", "model", "prompt", "tool_schema", "policy", "context_memory":
		return true
	default:
		return false
	}
}

func (set ChangeDigestSet) Digest() (string, error) {
	if err := set.Validate(); err != nil {
		return "", err
	}
	canonical := set.Clone()
	sort.Strings(canonical.ChangedComponents)
	return digestValue(canonical)
}

func (set ChangeDigestSet) Clone() ChangeDigestSet {
	set.ChangedComponents = append([]string(nil), set.ChangedComponents...)
	return set
}
