package harness

import "testing"

func validChildControlRequest(t *testing.T) ChildControlRequest {
	t.Helper()
	cause, err := NewEffectFailure(FailureClassCanceled, "parent_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	return ChildControlRequest{
		ParentNamespace: "interactive", ParentScopeKey: "tenant-1", ParentRunID: "parent", ParentEffectID: "effect-1",
		ParentRevision: 2, ParentCommitDigest: NewDigest([]byte("parent-commit")),
		ChildNamespace: "task", ChildScopeKey: "tenant-1", ChildRunID: "child",
		Kind: ChildControlCancel, Cause: cause, RequestedAt: 20,
	}
}

func TestChildControlRequestRequiresPhysicalIdentityAndMatchingCause(t *testing.T) {
	request := validChildControlRequest(t)
	if err := request.Validate(); err != nil {
		t.Fatal(err)
	}
	timedOut, _ := NewEffectFailure(FailureClassDeadline, "parent_timed_out")
	request.Cause = timedOut
	if err := request.Validate(); err == nil {
		t.Fatal("cancel control accepted a deadline cause")
	}
	request.Kind = ChildControlTimeout
	if err := request.Validate(); err != nil {
		t.Fatal(err)
	}
	request.ChildNamespace, request.ChildScopeKey, request.ChildRunID = request.ParentNamespace, request.ParentScopeKey, request.ParentRunID
	if err := request.Validate(); err == nil {
		t.Fatal("self control relation was accepted")
	}
}
