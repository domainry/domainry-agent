package agenteval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// Fact is transient checker input derived from durable state, receipts or
// artifacts. Data never enters the detached Suite; only the stable reference
// and hash attached to a RequirementCheck leave the checker boundary.
type Fact struct {
	Kind   string          `json:"kind"`
	ID     string          `json:"id"`
	Data   json.RawMessage `json:"data"`
	SHA256 string          `json:"sha256"`
}

func SealFact(kind, id string, value any) (Fact, error) {
	kind, id = strings.TrimSpace(kind), strings.TrimSpace(id)
	if kind == "" || id == "" {
		return Fact{}, fmt.Errorf("fact kind and ID are required")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return Fact{}, fmt.Errorf("encode fact %s: %w", id, err)
	}
	fact := Fact{Kind: kind, ID: id, Data: data}
	fact.SHA256, err = factDigest(fact)
	if err != nil {
		return Fact{}, err
	}
	return fact, nil
}

func validateFacts(facts []Fact) error {
	seen := map[string]bool{}
	for index, fact := range facts {
		fact.Kind, fact.ID = strings.TrimSpace(fact.Kind), strings.TrimSpace(fact.ID)
		key := fact.Kind + "\x00" + fact.ID
		if fact.Kind == "" || fact.ID == "" || seen[key] || !json.Valid(fact.Data) || !validSHA256(fact.SHA256) {
			return fmt.Errorf("driver fact %d is invalid or duplicated", index)
		}
		seen[key] = true
		digest, err := factDigest(Fact{Kind: fact.Kind, ID: fact.ID, Data: fact.Data})
		if err != nil || digest != fact.SHA256 {
			return fmt.Errorf("driver fact %d hash is invalid", index)
		}
	}
	return nil
}

func factDigest(fact Fact) (string, error) {
	raw, err := json.Marshal(struct {
		Kind string          `json:"kind"`
		ID   string          `json:"id"`
		Data json.RawMessage `json:"data"`
	}{fact.Kind, fact.ID, fact.Data})
	if err != nil {
		return "", fmt.Errorf("hash fact %s: %w", fact.ID, err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func findFact(facts []Fact, kind, id string) (Fact, error) {
	for _, fact := range facts {
		if fact.Kind == kind && fact.ID == id {
			return fact, nil
		}
	}
	return Fact{}, fmt.Errorf("required fact %s/%s is missing", kind, id)
}
