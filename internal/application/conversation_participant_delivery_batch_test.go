package application

import (
	"context"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type participantDeliveryBatchProbe struct {
	persistence.ConversationRepository
	persistence.ConversationCollaborationRepository
	authority                                                      sdk.ConversationAuthority
	delegation                                                     sdk.ConversationDelegation
	history                                                        sdk.ConversationDeliveryHistory
	historyCalls, delegationCalls                                  int
	authorityBatchCalls, authorityBatchItems, authoritySingleCalls int
	snapshotBatchCalls, snapshotBatchItems, snapshotSingleCalls    int
}

func (probe *participantDeliveryBatchProbe) ConversationDeliveryHistory(context.Context, string, int64, sdk.ConversationAuthority) (sdk.ConversationDeliveryHistory, error) {
	probe.historyCalls++
	return probe.history, nil
}

func (probe *participantDeliveryBatchProbe) PreviewConversationDeliveryVerification(context.Context, string, sdk.ConversationAuthority) (sdk.ConversationDeliveryVerification, error) {
	return sdk.ConversationDeliveryVerification{}, nil
}

func (probe *participantDeliveryBatchProbe) ConversationDelegation(context.Context, string, sdk.ConversationAuthority) (sdk.ConversationDelegation, error) {
	probe.delegationCalls++
	return probe.delegation, nil
}

func (probe *participantDeliveryBatchProbe) ConversationSourceAuthority(context.Context, sdk.ConversationRunReference, sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	probe.authoritySingleCalls++
	return sdk.ConversationAuthority{}, fmt.Errorf("single source authority read must not be used")
}

func (probe *participantDeliveryBatchProbe) ConversationSourceAuthorities(_ context.Context, queries []dataaccess.ConversationSourceAuthorityQuery) ([]dataaccess.ConversationSourceAuthorityResult, error) {
	probe.authorityBatchCalls++
	probe.authorityBatchItems += len(queries)
	results := make([]dataaccess.ConversationSourceAuthorityResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationSourceAuthorityResult{Query: query, Authority: probe.authority}
	}
	return results, nil
}

func (probe *participantDeliveryBatchProbe) ConversationSourceSnapshot(context.Context, sdk.ConversationRunReference, sdk.ConversationAuthority) (persistence.ConversationSourceSnapshot, error) {
	probe.snapshotSingleCalls++
	return persistence.ConversationSourceSnapshot{}, fmt.Errorf("single source snapshot read must not be used")
}

func (probe *participantDeliveryBatchProbe) ConversationSourceSnapshots(_ context.Context, queries []dataaccess.ConversationSourceSnapshotQuery) ([]dataaccess.ConversationSourceSnapshotResult, error) {
	probe.snapshotBatchCalls++
	probe.snapshotBatchItems += len(queries)
	results := make([]dataaccess.ConversationSourceSnapshotResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationSourceSnapshotResult{Query: query, Snapshot: persistence.ConversationSourceSnapshot{
			Authority: probe.authority,
			Run:       sdk.ConversationRun{ID: query.Reference.RunID, ConversationID: query.Reference.ConversationID},
		}}
	}
	return results, nil
}

func TestParticipantDeliveryAuthorizesOneHundredRootsWithCollectionReads(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "owner", RoleKey: "owner"}
	delegation := sdk.ConversationDelegation{ID: "delegation", OwnerUserID: authority.UserID}
	roots := make([]sdk.ConversationRunReference, 100)
	for index := range roots {
		roots[index] = sdk.ConversationRunReference{ConversationID: fmt.Sprintf("conversation-%03d", index), RunID: fmt.Sprintf("run-%03d", index), BeforeStep: 2}
	}
	probe := &participantDeliveryBatchProbe{
		authority:  authority,
		delegation: delegation,
		history: sdk.ConversationDeliveryHistory{Complete: true, Items: []sdk.ConversationDeliveryRecord{{
			Revision: 1,
			Kind:     "deliver",
			Delivery: sdk.ConversationDelegationDelivery{Evidence: roots},
		}}},
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo:              probe,
		sourceAuthorities: probe,
		sourceSnapshots:   probe,
		options:           ConversationOptions{CollaborationAuthorizer: allowCollaborationTestPolicy{}}},
	})
	if err := service.authorizeParticipantDeliverySharing(t.Context(), delegation, authority); err != nil {
		t.Fatal(err)
	}
	if probe.historyCalls != 1 || probe.authorityBatchCalls != 1 || probe.authorityBatchItems != len(roots) || probe.authoritySingleCalls != 0 {
		t.Fatalf("history=%d authority_batch=%d authority_items=%d authority_single=%d", probe.historyCalls, probe.authorityBatchCalls, probe.authorityBatchItems, probe.authoritySingleCalls)
	}
	if probe.snapshotBatchCalls != 1 || probe.snapshotBatchItems != len(roots) || probe.snapshotSingleCalls != 0 {
		t.Fatalf("snapshot_batch=%d snapshot_items=%d snapshot_single=%d", probe.snapshotBatchCalls, probe.snapshotBatchItems, probe.snapshotSingleCalls)
	}
	if probe.delegationCalls != 1 {
		t.Fatalf("delegation authorization was reloaded %d times", probe.delegationCalls)
	}
}
