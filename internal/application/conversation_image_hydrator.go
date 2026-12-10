package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationPreparedImage struct {
	authority agentsdk.ConversationAuthority
	sourced   bool
}

// conversationImageHydrator owns one model request's image authorization and
// byte cache. Source ledgers are prefetched as a collection; repeated blocks
// reuse the exact authorized attachment download. Unique attachment downloads
// remain singular because the storage contract has no batch-content port.
type conversationImageHydrator struct {
	service   conversationImageHydrationService
	snapshots dataaccess.ConversationSourceSnapshotBatchReader
	claim     persistence.ConversationClaim
	sourceCtx context.Context
	prepared  map[string]conversationPreparedImage
	downloads map[string][]byte
}

type conversationImageHydrationService interface {
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
	sharedEvidenceAuthority(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) (agentsdk.ConversationAuthority, error)
	readConversationImage(context.Context, agentsdk.ConversationImageReference, agentsdk.ConversationAuthority) ([]byte, error)
}

func newConversationImageHydrator(service conversationImageHydrationService, snapshots dataaccess.ConversationSourceSnapshotBatchReader, claim persistence.ConversationClaim) *conversationImageHydrator {
	return &conversationImageHydrator{
		service: service, snapshots: snapshots, claim: claim,
		prepared: make(map[string]conversationPreparedImage), downloads: make(map[string][]byte),
	}
}

func conversationImageHydrationKey(image agentsdk.ConversationImageReference) string {
	return mustConversationDigest(image)
}

func conversationImageDownloadKey(image agentsdk.ConversationImageReference, authority agentsdk.ConversationAuthority) string {
	return mustConversationDigest([]any{
		image.AttachmentID, image.ConversationID, image.Filename, image.ContentType,
		image.Bytes, image.SHA256, image.Revision,
		authority,
	})
}

func (hydrator *conversationImageHydrator) Prepare(ctx context.Context, groups [][]agentsdk.ConversationContentBlock) error {
	if hydrator == nil || hydrator.service == nil {
		return conversationFailure("unavailable", "message_image_source_unavailable")
	}
	sourceCtx := ctx
	type sourceImage struct {
		image agentsdk.ConversationImageReference
		ref   agentsdk.ConversationRunReference
	}
	images := make([]sourceImage, 0)
	references := make([]agentsdk.ConversationRunReference, 0)
	seenReferences := make(map[agentsdk.ConversationRunReference]bool)
	prepared := make(map[string]conversationPreparedImage)
	for _, blocks := range groups {
		for _, block := range blocks {
			if block.Type != "image" || block.Image == nil {
				continue
			}
			image := *block.Image
			if image.Source == nil {
				if image.ConversationID != hydrator.claim.Run.ConversationID {
					return conversationFailure("forbidden", "message_image_source_unavailable")
				}
				prepared[conversationImageHydrationKey(image)] = conversationPreparedImage{authority: hydrator.claim.Authority}
				continue
			}
			ref := *image.Source
			if ref.ConversationID != image.ConversationID || ref.RunID == "" {
				return conversationFailure("unavailable", "message_image_reference_invalid")
			}
			images = append(images, sourceImage{image: image, ref: ref})
			if !seenReferences[ref] {
				seenReferences[ref] = true
				references = append(references, ref)
			}
		}
	}
	if len(references) == 0 {
		hydrator.sourceCtx, hydrator.prepared = sourceCtx, prepared
		return nil
	}
	var err error
	if hydrator.claim.Run.BackgroundTask != nil && hydrator.claim.Run.BackgroundTask.DelegationID != "" {
		sourceCtx, err = hydrator.service.delegationRunSourceContext(sourceCtx, hydrator.claim.Run, hydrator.claim.Authority)
		if err != nil {
			return err
		}
	}
	audit := hydrator.service.sourceAudit(hydrator.claim.Authority, hydrator.claim.Run.ConversationID)
	if err = audit.preloadGraph(sourceCtx, references); err != nil {
		return fmt.Errorf("preload Conversation image source graph: %w", err)
	}
	type authorizedSnapshot struct {
		authority agentsdk.ConversationAuthority
		snapshot  persistence.ConversationSourceSnapshot
	}
	snapshots := make(map[agentsdk.ConversationRunReference]authorizedSnapshot, len(references))
	pendingQueries := make([]dataaccess.ConversationSourceSnapshotQuery, 0, len(references))
	pendingReferences := make([]agentsdk.ConversationRunReference, 0, len(references))
	for index, ref := range references {
		if _, err = audit.run(sourceCtx, ref); err != nil {
			return fmt.Errorf("authorize Conversation image source at index %d: %w", index, err)
		}
		producer, resolveErr := hydrator.service.sharedEvidenceAuthority(sourceCtx, ref, hydrator.claim.Authority)
		if resolveErr != nil {
			return fmt.Errorf("resolve Conversation image source authority at index %d: %w", index, resolveErr)
		}
		key := sourceSnapshotKey{reference: ref, authority: producer}
		if entry, loaded := audit.preloaded[key]; loaded {
			if entry.err != nil {
				return fmt.Errorf("read Conversation image source at index %d: %w", index, entry.err)
			}
			if entry.snapshot.Run.ID != ref.RunID || entry.snapshot.Run.ConversationID != ref.ConversationID {
				return fmt.Errorf("read Conversation image source at index %d: %w", index, conversationFailure("conflict", "source_reference_invalid"))
			}
			snapshots[ref] = authorizedSnapshot{authority: producer, snapshot: entry.snapshot}
			continue
		}
		pendingQueries = append(pendingQueries, dataaccess.ConversationSourceSnapshotQuery{Reference: ref, Authority: producer})
		pendingReferences = append(pendingReferences, ref)
	}
	loaded, err := newConversationSourceSnapshotQueryBatch(hydrator.snapshots).Load(sourceCtx, pendingQueries)
	if err != nil {
		return err
	}
	for index, snapshot := range loaded {
		query := pendingQueries[index]
		snapshots[pendingReferences[index]] = authorizedSnapshot{authority: query.Authority, snapshot: snapshot}
	}
	for index, item := range images {
		authorized, loaded := snapshots[item.ref]
		if !loaded || !snapshotContainsConversationImage(authorized.snapshot, item.image) {
			return fmt.Errorf("verify Conversation image source at index %d: %w", index, conversationFailure("forbidden", "message_image_source_unavailable"))
		}
		prepared[conversationImageHydrationKey(item.image)] = conversationPreparedImage{authority: authorized.authority, sourced: true}
	}
	for key, data := range audit.images {
		hydrator.downloads[key] = append([]byte(nil), data...)
	}
	hydrator.sourceCtx, hydrator.prepared = sourceCtx, prepared
	return nil
}

func (hydrator *conversationImageHydrator) Hydrate(ctx context.Context, blocks []agentsdk.ConversationContentBlock) ([]agentsdk.ConversationContentBlock, error) {
	out := cloneConversationContentBlocks(blocks)
	for index := range out {
		if out[index].Type != "image" || out[index].Image == nil {
			continue
		}
		image := *out[index].Image
		prepared, loaded := hydrator.prepared[conversationImageHydrationKey(image)]
		if !loaded {
			return nil, conversationFailure("unavailable", "message_image_source_unavailable")
		}
		downloadKey := conversationImageDownloadKey(image, prepared.authority)
		data, downloaded := hydrator.downloads[downloadKey]
		if !downloaded {
			readCtx := ctx
			if prepared.sourced {
				readCtx = hydrator.sourceCtx
			}
			var err error
			data, err = hydrator.service.readConversationImage(readCtx, image, prepared.authority)
			if err != nil {
				return nil, fmt.Errorf("hydrate Conversation image at block %d: %w", index, err)
			}
			hydrator.downloads[downloadKey] = append([]byte(nil), data...)
		}
		out[index].Image.Data = append([]byte(nil), data...)
	}
	return out, nil
}
