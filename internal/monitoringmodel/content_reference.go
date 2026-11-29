package monitoringmodel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
)

var contentReferenceKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// ContentReference creates the only value that may connect a safe Trace span
// to sensitive Owner state. It is opaque and non-reversible; raw record IDs,
// prompts, tool arguments, and customer data never enter Tempo.
func ContentReference(kind string, parts ...any) string {
	kind = strings.TrimSpace(kind)
	if !contentReferenceKindPattern.MatchString(kind) {
		return ""
	}
	raw, err := json.Marshal(parts)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return kind + ":" + hex.EncodeToString(digest[:])
}
