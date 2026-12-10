package application

import (
	"context"
	"errors"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type agreementHistoryBatchRepository struct {
	*contractPublicationTestRepository
	items      []sdk.ConversationAgreementRevision
	pointReads int
}

func (repo *agreementHistoryBatchRepository) ConversationAgreementHistory(context.Context, string, int64, sdk.ConversationAuthority) (sdk.ConversationAgreementHistory, error) {
	return sdk.ConversationAgreementHistory{Items: append([]sdk.ConversationAgreementRevision(nil), repo.items...), Complete: true}, nil
}

func (repo *agreementHistoryBatchRepository) ConversationContractPublicationRecord(context.Context, string, int64, sdk.ConversationAuthority) (persistence.ConversationContractPublicationRecord, error) {
	repo.pointReads++
	return persistence.ConversationContractPublicationRecord{}, errors.New("agreement history used point publication read")
}

type agreementHistoryPublicationBatchProbe struct {
	calls     int
	widths    []int
	itemError error
}

func (probe *agreementHistoryPublicationBatchProbe) ConversationContractPublications(_ context.Context, queries []dataaccess.ConversationContractPublicationQuery) ([]dataaccess.ConversationContractPublicationResult, error) {
	probe.calls++
	probe.widths = append(probe.widths, len(queries))
	results := make([]dataaccess.ConversationContractPublicationResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationContractPublicationResult{
			Query:      query,
			Delegation: sdk.ConversationDelegation{ID: query.DelegationID},
			Record: persistence.ConversationContractPublicationRecord{
				Agreement: sdk.ConversationAgreementRevision{Revision: query.Revision},
			},
		}
	}
	if probe.itemError != nil && len(results) > 0 {
		results[len(results)-1].Err = probe.itemError
	}
	return results, nil
}

func TestConversationAgreementHistoryLoadsPublicationPageAsOneBatch(t *testing.T) {
	for _, width := range []int{1, 10, 20} {
		t.Run(fmt.Sprintf("width_%d", width), func(t *testing.T) {
			base, fixture, policy, authority, _ := contractPublicationServiceFixture()
			repo := &agreementHistoryBatchRepository{contractPublicationTestRepository: fixture, items: make([]sdk.ConversationAgreementRevision, width)}
			for index := range repo.items {
				repo.items[index].Revision = int64(index + 1)
			}
			probe := &agreementHistoryPublicationBatchProbe{}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: base.runtimeID,
				repo:    repo,
				options: ConversationOptions{CollaborationAuthorizer: policy}},
			})
			service.contractSources = probe

			page, err := service.ConversationAgreementHistory(t.Context(), fixture.d.ID, 0, authority)
			if err != nil || len(page.Items) != width || probe.calls != 1 || len(probe.widths) != 1 || probe.widths[0] != width || repo.pointReads != 0 {
				t.Fatalf("items=%d/%d batch_calls=%d widths=%v point_reads=%d err=%v", len(page.Items), width, probe.calls, probe.widths, repo.pointReads, err)
			}
		})
	}
}

func TestConversationAgreementHistoryPreservesBatchItemCause(t *testing.T) {
	base, fixture, policy, authority, _ := contractPublicationServiceFixture()
	repo := &agreementHistoryBatchRepository{contractPublicationTestRepository: fixture, items: []sdk.ConversationAgreementRevision{{Revision: 1}}}
	cause := errors.New("publication storage unavailable")
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: base.runtimeID,
		repo:    repo,
		options: ConversationOptions{CollaborationAuthorizer: policy}},
	})
	service.contractSources = &agreementHistoryPublicationBatchProbe{itemError: cause}

	if _, err := service.ConversationAgreementHistory(t.Context(), fixture.d.ID, 0, authority); !errors.Is(err, cause) || repo.pointReads != 0 {
		t.Fatalf("batch item cause was not preserved: err=%v point_reads=%d", err, repo.pointReads)
	}
}
