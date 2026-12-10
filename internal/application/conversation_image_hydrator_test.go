package application

import (
	"bytes"
	"context"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/artifact"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationImageHydratorRepository struct {
	persistence.ConversationRepository
	persistence.ConversationAttachmentRepository
	persistence.ConversationSourceRepository
	authority sdk.ConversationAuthority
	record    persistence.ConversationAttachmentRecord
	content   []byte
	snapshot  persistence.ConversationSourceSnapshot

	conversationReads int
	attachmentReads   int
	contentReads      int
	snapshotSingles   int
	snapshotBatches   int
}

func (repo *conversationImageHydratorRepository) Get(_ context.Context, conversationID string, authority sdk.ConversationAuthority) (sdk.Conversation, error) {
	repo.conversationReads++
	if authority != repo.authority || conversationID != repo.record.Attachment.ConversationID {
		return sdk.Conversation{}, conversationFailure("not_found", "conversation_not_found")
	}
	return sdk.Conversation{ID: conversationID, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID}, nil
}

func (repo *conversationImageHydratorRepository) AttachmentRecord(_ context.Context, id string, authority sdk.ConversationAuthority) (persistence.ConversationAttachmentRecord, error) {
	repo.attachmentReads++
	if authority != repo.authority || id != repo.record.Attachment.ID {
		return persistence.ConversationAttachmentRecord{}, conversationFailure("not_found", "attachment_not_found")
	}
	return repo.record, nil
}

func (repo *conversationImageHydratorRepository) AttachmentContent(_ context.Context, id string, authority sdk.ConversationAuthority) ([]byte, error) {
	repo.contentReads++
	if authority != repo.authority || id != repo.record.Attachment.ID {
		return nil, conversationFailure("not_found", "attachment_content_not_found")
	}
	return append([]byte(nil), repo.content...), nil
}

func (repo *conversationImageHydratorRepository) ConversationSourceSnapshot(_ context.Context, reference sdk.ConversationRunReference, authority sdk.ConversationAuthority) (persistence.ConversationSourceSnapshot, error) {
	repo.snapshotSingles++
	if authority != repo.authority || reference.ConversationID != repo.snapshot.Run.ConversationID || reference.RunID != repo.snapshot.Run.ID {
		return persistence.ConversationSourceSnapshot{}, conversationFailure("not_found", "source_not_found")
	}
	return repo.snapshot, nil
}

func (repo *conversationImageHydratorRepository) ConversationSourceSnapshots(_ context.Context, queries []dataaccess.ConversationSourceSnapshotQuery) ([]dataaccess.ConversationSourceSnapshotResult, error) {
	repo.snapshotBatches++
	results := make([]dataaccess.ConversationSourceSnapshotResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
		if query.Authority != repo.authority || query.Reference.ConversationID != repo.snapshot.Run.ConversationID || query.Reference.RunID != repo.snapshot.Run.ID {
			results[index].Err = conversationFailure("not_found", "source_not_found")
			continue
		}
		results[index].Snapshot = repo.snapshot
	}
	return results, nil
}

type conversationImageHydratorPolicy struct{ calls int }

func (policy *conversationImageHydratorPolicy) AuthorizeConversationAttachment(ctx context.Context, _ string, _ sdk.ConversationAuthority) error {
	policy.calls++
	return ctx.Err()
}

func TestConversationImageHydratorBatchesSourcesAndReusesDownloads(t *testing.T) {
	authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	data := []byte("verified-image-bytes")
	image := sdk.ConversationImageReference{
		AttachmentID:   "art_0123456789abcdef0123456789abcdef",
		ConversationID: "conversation",
		Filename:       "proof.png", ContentType: "image/png", Bytes: int64(len(data)), SHA256: artifact.Hash(data), Revision: 1, Detail: "high",
	}
	reference := sdk.ConversationRunReference{ConversationID: image.ConversationID, RunID: "source-run"}
	sourced := image
	sourced.Source = &reference
	block := sdk.ConversationContentBlock{Type: "image", Image: &sourced}
	repository := &conversationImageHydratorRepository{
		authority: authority,
		record: persistence.ConversationAttachmentRecord{Attachment: sdk.ConversationAttachment{
			ID: image.AttachmentID, ConversationID: image.ConversationID, Filename: image.Filename, ContentType: image.ContentType,
			Bytes: image.Bytes, SHA256: image.SHA256, Revision: image.Revision, State: "stored",
		}},
		content: data,
		snapshot: persistence.ConversationSourceSnapshot{
			Authority: authority,
			Run:       sdk.ConversationRun{ID: reference.RunID, ConversationID: reference.ConversationID},
			Input:     &sdk.ConversationModelRequest{Messages: []sdk.ConversationModelMessage{{Role: "user", ContentBlocks: []sdk.ConversationContentBlock{{Type: "image", Image: &image}}}}},
		},
	}
	policy := &conversationImageHydratorPolicy{}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, sourceSnapshots: repository,
		options: ConversationOptions{AttachmentAuthorizer: policy}},
	})
	request := sdk.ConversationModelRequest{Messages: []sdk.ConversationModelMessage{
		{Role: "user", ContentBlocks: []sdk.ConversationContentBlock{block, block}},
		{Role: "user", ContentBlocks: []sdk.ConversationContentBlock{block, block}},
	}}
	claim := persistence.ConversationClaim{Authority: authority, Run: sdk.ConversationRun{ID: "current-run", ConversationID: image.ConversationID}}
	out, err := service.hydrateConversationModelRequest(t.Context(), claim, request)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range out.Messages {
		for _, hydrated := range message.ContentBlocks {
			if hydrated.Image == nil || !bytes.Equal(hydrated.Image.Data, data) {
				t.Fatal("model image was not hydrated from the authorized snapshot")
			}
		}
	}
	if len(request.Messages[0].ContentBlocks[0].Image.Data) != 0 {
		t.Fatal("image hydration mutated the frozen request")
	}
	if repository.snapshotBatches != 1 || repository.snapshotSingles != 0 || repository.attachmentReads != 2 || repository.contentReads != 1 || repository.conversationReads != 2 || policy.calls != 2 {
		t.Fatalf("image request repeated source or attachment I/O: snapshots=%d/%d attachment=%d content=%d conversations=%d authorizations=%d", repository.snapshotBatches, repository.snapshotSingles, repository.attachmentReads, repository.contentReads, repository.conversationReads, policy.calls)
	}
}
