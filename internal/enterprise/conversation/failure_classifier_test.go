package conversation

import (
	"errors"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

func TestFailureClassifierDoesNotInferFromCodeSubstrings(t *testing.T) {
	classifier := NewFailureClassifier()
	if got := classifier.Classify(nil, "authorization_timeout_invalid_unavailable"); got != harness.FailureClassTerminal {
		t.Fatalf("unknown code class=%q", got)
	}
	if got := classifier.Classify(errors.New("authorization denied timeout"), "unknown"); got != harness.FailureClassTerminal {
		t.Fatalf("untyped cause class=%q", got)
	}
	if got := classifier.Classify(nil, "provider_rate_limited"); got != harness.FailureClassRetryable {
		t.Fatalf("known code class=%q", got)
	}
}
