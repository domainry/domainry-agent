package conversation

import (
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

func TestModelMemoryEvidenceSealsOnlyExplicitSelectedIdentity(t *testing.T) {
	effect, handler := modelEffectFixture(t, &modelEffectHostFixture{})
	request, err := handler.decodeRequest(effect)
	if err != nil {
		t.Fatal(err)
	}
	identity := ModelMemoryIdentity{
		ProviderKey: "memory.fixture", MemoryID: "memory-1", Revision: "7", ContentHash: string(harness.NewDigest([]byte("memory content"))),
	}
	request.Request.MemoryContext = &agentsdk.MemoryContextSnapshot{
		ID: "snapshot-1", ContentHash: string(harness.NewDigest([]byte("snapshot"))), Items: []agentsdk.MemoryContextItem{{ID: identity.MemoryID}},
		Receipts: []agentsdk.MemoryContextReceipt{{ProviderKey: identity.ProviderKey, MemoryID: identity.MemoryID, Revision: identity.Revision, ContentHash: identity.ContentHash, Decision: agentsdk.AgentMemoryDecisionSelected}},
	}
	request.Memory, err = NewModelMemorySelection(request.Request.MemoryContext)
	if err != nil {
		t.Fatal(err)
	}
	claims := ModelMemoryEvidenceClaims{
		Tokens: &ModelMemoryTokenClaims{
			TokenizerIdentity: "tokenizer", TokenizerVersion: "1", FullProviderDigest: harness.NewDigest([]byte("full")), BaselineProviderDigest: harness.NewDigest([]byte("baseline")), FullTokens: 17, BaselineTokens: 11,
		},
		AdoptionKnown: true, Adopted: []ModelMemoryIdentity{identity},
	}
	resultDigest := harness.NewDigest([]byte("result"))
	evidence, err := sealModelMemoryEvidence(request, effect.ID, resultDigest, &claims)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Tokens == nil || evidence.Tokens.SelectedTokens != 6 || !evidence.AdoptionKnown || len(evidence.Adoptions) != 1 || evidence.Adoptions[0].EffectID != effect.ID || evidence.Adoptions[0].ResultDigest != resultDigest {
		t.Fatalf("sealed evidence=%+v", evidence)
	}
	// Selection receipts alone are not adoption evidence.
	if evidence, err = sealModelMemoryEvidence(request, effect.ID, resultDigest, nil); err != nil || evidence != nil {
		t.Fatalf("selection receipt became adoption evidence: evidence=%+v err=%v", evidence, err)
	}
	claims.Adopted[0].MemoryID = "unselected"
	if _, err = sealModelMemoryEvidence(request, effect.ID, resultDigest, &claims); !errors.Is(err, ErrModelEffectInvalid) {
		t.Fatalf("unselected adoption identity was accepted: %v", err)
	}
}
