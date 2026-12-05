package conversation

import (
	"encoding/json"
	"fmt"

	"github.com/domainry/domainry-agent/internal/harness"
)

// JSONStringDigest is the cross-layer identity for a logical string value.
// Tool argument confirmations hash the JSON string encoding of the argument
// document, matching the public Tool-host contract.
func JSONStringDigest(value string) (harness.Digest, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode JSON string digest input: %w", err)
	}
	return harness.NewDigest(raw), nil
}
