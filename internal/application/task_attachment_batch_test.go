package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

type taskAttachmentBatchStorageStub struct {
	bodies                        map[string][]byte
	putCalls, readCalls           int
	putBatchCalls, readBatchCalls int
	putItemErr                    error
}

func (storage *taskAttachmentBatchStorageStub) PutAttachmentContent(_ context.Context, id, _ string, data []byte, _ agentsdk.ConversationAuthority) (string, error) {
	storage.putCalls++
	if storage.putItemErr != nil {
		return "", storage.putItemErr
	}
	ref := "body:" + id
	storage.bodies[ref] = append([]byte(nil), data...)
	return ref, nil
}

func (storage *taskAttachmentBatchStorageStub) ReadAttachmentContent(_ context.Context, id, ref string, _ agentsdk.ConversationAuthority) ([]byte, error) {
	storage.readCalls++
	value, found := storage.bodies[ref]
	if !found {
		return nil, fmt.Errorf("attachment %s missing", id)
	}
	return append([]byte(nil), value...), nil
}

func (*taskAttachmentBatchStorageStub) DeleteAttachmentContent(context.Context, string, agentsdk.ConversationAuthority) error {
	return nil
}

func (storage *taskAttachmentBatchStorageStub) PutAttachmentContentBatch(_ context.Context, items []TaskAttachmentPutItem, _ agentsdk.ConversationAuthority) ([]TaskAttachmentPutResult, error) {
	storage.putBatchCalls++
	results := make([]TaskAttachmentPutResult, len(items))
	for index, item := range items {
		ref := "body:" + item.AttachmentID
		storage.bodies[ref] = append([]byte(nil), item.Data...)
		results[len(items)-1-index] = TaskAttachmentPutResult{Index: item.Index, AttachmentID: item.AttachmentID, BodyRef: ref, Err: storage.putItemErr}
	}
	return results, nil
}

func (storage *taskAttachmentBatchStorageStub) ReadAttachmentContentBatch(_ context.Context, items []TaskAttachmentReadItem, _ agentsdk.ConversationAuthority) ([]TaskAttachmentReadResult, error) {
	storage.readBatchCalls++
	results := make([]TaskAttachmentReadResult, len(items))
	for index, item := range items {
		results[len(items)-1-index] = TaskAttachmentReadResult{
			Index: item.Index, AttachmentID: item.AttachmentID, Data: append([]byte(nil), storage.bodies[item.BodyRef]...),
		}
	}
	return results, nil
}

func TestTaskAttachmentCoordinatorUsesRealBatchForBoundedCollection(t *testing.T) {
	// The public Task contract caps attachments at four, so the meaningful
	// boundary test is 1/max rather than the unrepresentable 1/10/100 shape.
	for _, size := range []int{1, agentsdk.TaskAttachmentMaxCount} {
		t.Run(fmt.Sprintf("attachments_%d", size), func(t *testing.T) {
			storage := &taskAttachmentBatchStorageStub{bodies: map[string][]byte{}}
			coordinator := &taskAttachmentCoordinator{}
			if err := coordinator.Configure(storage, "runtime-1"); err != nil {
				t.Fatal(err)
			}
			attachments := make([]agentsdk.TaskAttachment, size)
			for index := range attachments {
				data := []byte(fmt.Sprintf("attachment-%d", index))
				digest := sha256.Sum256(data)
				attachments[index] = agentsdk.TaskAttachment{
					ID: fmt.Sprintf("att_%032x", index+1), Filename: fmt.Sprintf("input-%d.pdf", index), ContentType: "application/pdf",
					Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:]), Data: data,
				}
			}
			identity := agentsdk.ExecutionIdentity{Initiator: agentsdk.PrincipalReference{UserID: "user-1", RoleKey: "operator"}}
			persisted, err := coordinator.Persist(t.Context(), agentsdk.TaskRequest{TenantID: "tenant-1", Identity: identity, Attachments: attachments})
			if err != nil {
				t.Fatal(err)
			}
			materialized, err := coordinator.Materialize(t.Context(), agentTaskRunWithAttachments("tenant-1", identity, persisted))
			if err != nil {
				t.Fatal(err)
			}
			if len(materialized) != size {
				t.Fatalf("materialized=%d want=%d", len(materialized), size)
			}
			if size == 1 {
				if storage.putCalls != 1 || storage.readCalls != 1 || storage.putBatchCalls != 0 || storage.readBatchCalls != 0 {
					t.Fatalf("single calls put=%d read=%d batch_put=%d batch_read=%d", storage.putCalls, storage.readCalls, storage.putBatchCalls, storage.readBatchCalls)
				}
			} else if storage.putCalls != 0 || storage.readCalls != 0 || storage.putBatchCalls != 1 || storage.readBatchCalls != 1 {
				t.Fatalf("batch calls put=%d read=%d batch_put=%d batch_read=%d", storage.putCalls, storage.readCalls, storage.putBatchCalls, storage.readBatchCalls)
			}
		})
	}
}

func TestTaskAttachmentCoordinatorPreservesBatchItemError(t *testing.T) {
	cause := errors.New("content store rejected item")
	storage := &taskAttachmentBatchStorageStub{bodies: map[string][]byte{}, putItemErr: cause}
	coordinator := &taskAttachmentCoordinator{}
	if err := coordinator.Configure(storage, "runtime-1"); err != nil {
		t.Fatal(err)
	}
	attachments := make([]agentsdk.TaskAttachment, 2)
	for index := range attachments {
		data := []byte(fmt.Sprintf("attachment-%d", index))
		digest := sha256.Sum256(data)
		attachments[index] = agentsdk.TaskAttachment{
			ID: fmt.Sprintf("att_%032x", index+1), Filename: fmt.Sprintf("input-%d.pdf", index), ContentType: "application/pdf",
			Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:]), Data: data,
		}
	}
	identity := agentsdk.ExecutionIdentity{Initiator: agentsdk.PrincipalReference{UserID: "user-1", RoleKey: "operator"}}
	_, err := coordinator.Persist(t.Context(), agentsdk.TaskRequest{TenantID: "tenant-1", Identity: identity, Attachments: attachments})
	if !errors.Is(err, cause) || storage.putBatchCalls != 1 || storage.putCalls != 0 {
		t.Fatalf("error=%v batch_calls=%d single_calls=%d", err, storage.putBatchCalls, storage.putCalls)
	}
}

func agentTaskRunWithAttachments(tenantID string, identity agentsdk.ExecutionIdentity, attachments []agentsdk.TaskAttachment) agentmodel.AgentTaskRun {
	return agentmodel.AgentTaskRun{TenantID: tenantID, Identity: identity, Attachments: attachments}
}
