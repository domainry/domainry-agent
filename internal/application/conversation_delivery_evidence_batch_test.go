package application

import (
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func TestConversationDeliveryValidatesEvidenceAsOneSourceBatch(t *testing.T) {
	for _, count := range []int{1, 10, 32} {
		t.Run(fmt.Sprintf("evidence_%d", count), func(t *testing.T) {
			authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
			repo := &modelHistorySourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{}}
			evidence := make([]sdk.ConversationRunReference, count)
			for index := range evidence {
				evidence[index] = sdk.ConversationRunReference{ConversationID: fmt.Sprintf("conversation-%03d", index), RunID: fmt.Sprintf("run-%03d", index)}
				repo.snapshots[evidence[index].RunID] = persistence.ConversationSourceSnapshot{
					Authority: authority,
					Run:       sdk.ConversationRun{ID: evidence[index].RunID, ConversationID: evidence[index].ConversationID},
				}
			}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repo, sourceSnapshots: repo, sourceAuthorities: repo}})
			delegation := sdk.ConversationDelegation{Brief: sdk.ConversationTaskBrief{Version: 1}}
			delivery := &sdk.ConversationDelegationDelivery{BriefVersion: 1, Summary: "Completed evidence batch", Evidence: evidence}
			if err := service.validateConversationDelivery(t.Context(), delegation, delivery, authority); err != nil || repo.batchReads != 1 || repo.batchItems != count || repo.reads != 0 || repo.authorityBatches != 1 || repo.authorityItems != count || repo.authorityReads != 0 {
				t.Fatalf("count=%d snapshots=%d/%d snapshot_single=%d authorities=%d/%d authority_single=%d err=%v", count, repo.batchReads, repo.batchItems, repo.reads, repo.authorityBatches, repo.authorityItems, repo.authorityReads, err)
			}
		})
	}
}
