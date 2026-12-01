package execution

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const InteractiveEvidenceBindingsConfigKey = "interactive_evidence_bindings"

var interactiveEvidenceField = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,127}$`)

type InteractiveEvidenceBindingPart struct {
	Field   string `json:"field,omitempty"`
	Literal string `json:"literal,omitempty"`
}

type InteractiveEvidenceBinding struct {
	TargetField string                           `json:"target_field"`
	ObjectKey   string                           `json:"object_key"`
	Parts       []InteractiveEvidenceBindingPart `json:"parts"`
}

type interactiveEvidenceBindingsConfig struct {
	Version  int                          `json:"version"`
	Bindings []InteractiveEvidenceBinding `json:"bindings"`
}

// InteractiveEvidenceBindings compiles the product-owned declaration that
// binds structured output fields to exact fields from a cited business record.
// Other Agent config remains product-owned and is intentionally ignored here.
func InteractiveEvidenceBindings(config map[string]any) ([]InteractiveEvidenceBinding, error) {
	value, exists := config[InteractiveEvidenceBindingsConfigKey]
	if !exists {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > 16<<10 {
		return nil, fmt.Errorf("interactive evidence bindings are invalid or exceed 16 KiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var declared interactiveEvidenceBindingsConfig
	if err = decoder.Decode(&declared); err != nil {
		return nil, fmt.Errorf("interactive evidence bindings are invalid: %w", err)
	}
	var trailing any
	if err = decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("interactive evidence bindings contain trailing data")
	}
	if declared.Version != 1 || len(declared.Bindings) < 1 || len(declared.Bindings) > 32 {
		return nil, fmt.Errorf("interactive evidence bindings require version 1 and 1-32 bindings")
	}
	seen := map[string]bool{}
	for index, binding := range declared.Bindings {
		binding.TargetField = strings.TrimSpace(binding.TargetField)
		binding.ObjectKey = strings.TrimSpace(binding.ObjectKey)
		if !interactiveEvidenceField.MatchString(binding.TargetField) || !interactiveEvidenceField.MatchString(binding.ObjectKey) || len(binding.Parts) < 1 || len(binding.Parts) > 16 {
			return nil, fmt.Errorf("interactive evidence binding %d is invalid", index)
		}
		key := binding.TargetField + "\x00" + binding.ObjectKey
		if seen[key] {
			return nil, fmt.Errorf("interactive evidence binding %d is duplicated", index)
		}
		seen[key] = true
		for partIndex, part := range binding.Parts {
			part.Field = strings.TrimSpace(part.Field)
			part.Literal = strings.TrimSpace(part.Literal)
			if (part.Field == "") == (part.Literal == "") || part.Field != "" && !interactiveEvidenceField.MatchString(part.Field) || len(part.Literal) > 256 || strings.ContainsRune(part.Literal, 0) {
				return nil, fmt.Errorf("interactive evidence binding %d part %d is invalid", index, partIndex)
			}
			binding.Parts[partIndex] = part
		}
		declared.Bindings[index] = binding
	}
	return declared.Bindings, nil
}
