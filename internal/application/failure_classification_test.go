package application

import (
	"context"
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

func TestFailureClassFromCauseUsesTypedFactsOnly(t *testing.T) {
	failure, err := harness.NewEffectFailure(harness.FailureClassAuthorization, "access_rejected")
	if err != nil {
		t.Fatal(err)
	}
	classified, err := harnessports.NewClassifiedEffectError(harness.EffectOutcomeFailed, failure, errors.New("arbitrary text"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		cause error
		want  harness.FailureClass
	}{
		{name: "effect", cause: classified, want: harness.FailureClassAuthorization},
		{name: "deadline", cause: context.DeadlineExceeded, want: harness.FailureClassDeadline},
		{name: "retryable", cause: &agentsdk.Error{Class: agentsdk.ErrorClassInternal, Retryable: true}, want: harness.FailureClassRetryable},
		{name: "forbidden", cause: &agentsdk.Error{Class: agentsdk.ErrorClassForbidden}, want: harness.FailureClassAuthorization},
		{name: "message is not parsed", cause: errors.New("authorization denied timeout invalid unavailable"), want: harness.FailureClassTerminal},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := failureClassFromCause(test.cause, harness.FailureClassTerminal); got != test.want {
				t.Fatalf("class=%q want=%q", got, test.want)
			}
		})
	}
}
