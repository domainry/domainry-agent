package application

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func decodeArtifactToolResult(raw []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return conversationFailure("conflict", "artifact_result_invalid")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return conversationFailure("conflict", "artifact_result_invalid")
	}
	return nil
}

func (h *PersonalConversationHost) AuthorizeConversationToolResult(ctx context.Context, in agentsdk.ConversationToolRequest, result agentsdk.ConversationToolResult) error {
	if _, ok := artifactTool(in.Call.Name); !ok || result.Status != "completed" {
		return nil
	}
	if h.artifacts == nil {
		return conversationFailure("unavailable", "artifacts_unavailable")
	}
	_, err := h.artifacts.sourceAudit(in.Authority, in.ConversationID).artifactToolRecord(ctx, agentsdk.ConversationRunReference{ConversationID: in.ConversationID, RunID: in.RunID}, persistence.ConversationToolExecution{Step: in.Step, Call: in.Call, Definition: in.Definition, Result: &result})
	return err
}

func (audit *conversationSourceAudit) artifactToolRecord(ctx context.Context, owner agentsdk.ConversationRunReference, execution persistence.ConversationToolExecution) ([]agentsdk.ConversationRunReference, error) {
	return audit.artifactToolResult(ctx, owner, execution, false)
}

// deliveryRead is set only after the collaboration projection authorizes the
// saved delivery. Ordinary history/result replay retains the execution policy.
func (audit *conversationSourceAudit) artifactToolResult(ctx context.Context, owner agentsdk.ConversationRunReference, execution persistence.ConversationToolExecution, deliveryRead bool) ([]agentsdk.ConversationRunReference, error) {
	definition, ok := artifactTool(execution.Call.Name)
	if !ok || !sameConversationToolDefinition(definition, execution.Definition) {
		return nil, conversationFailure("conflict", "tool_changed")
	}
	policy := audit.state.options.PersonalAuthorizer
	if policy == nil {
		return nil, conversationFailure("unavailable", "artifacts_unavailable")
	}
	request := agentsdk.ConversationToolRequest{Authority: audit.a, ConversationID: owner.ConversationID, RunID: owner.RunID, Step: execution.Step, Call: execution.Call, Definition: definition}
	var err error
	if !deliveryRead {
		decision, err := audit.s.authorizeConversationTool(ctx, policy, request)
		if err != nil {
			return nil, err
		}
		if !decision.Granted {
			return nil, conversationFailure("forbidden", "tool_access_denied")
		}
		if definition.Key == "artifact_edit" || definition.Key == "artifact_export" {
			request, err = artifactReadAuthorizationRequest(request)
			if err != nil {
				return nil, err
			}
			decision, err := audit.s.authorizeConversationTool(ctx, policy, request)
			if err != nil {
				return nil, err
			}
			if !decision.Granted {
				return nil, conversationFailure("forbidden", "tool_access_denied")
			}
		}
	} else if definition.Effect != "write" {
		// Saved enumeration results still require enumeration access. The
		// producer's execution profile is irrelevant to the reader's grant.
		var args any
		if err := decodeArtifactToolResult([]byte(request.Call.Arguments), &args); err != nil {
			return nil, err
		}
		if _, err := audit.s.artifactAccess(ctx, audit.a, definition.Key, args); err != nil {
			return nil, err
		}
	}
	var roots []agentsdk.ConversationRunReference
	checkLoaded := func(meta agentsdk.ConversationArtifact, record persistence.ConversationArtifactRecord) error {
		if meta.Version < 1 || mustConversationDigest(record.Artifact) != mustConversationDigest(meta) || record.Sources == nil || record.Sources.Version != 1 || len(record.Sources.Omitted) != 0 {
			return conversationFailure("conflict", "artifact_result_invalid")
		}
		part, err := audit.sources(ctx, record.Sources)
		roots = mergeConversationSources(roots, part)
		return err
	}
	check := func(meta agentsdk.ConversationArtifact) (persistence.ConversationArtifactRecord, error) {
		// Agent owns current artifact authorization and owner-scoped access;
		// reading never acquires a mutation lease or repeats the operation.
		reader, err := audit.s.artifactAccess(ctx, audit.a, "artifact_read", map[string]any{"id": meta.ID, "version": meta.Version})
		if err != nil {
			return persistence.ConversationArtifactRecord{}, err
		}
		record, err := reader.ArtifactRecord(ctx, meta.ID, meta.Version, audit.a)
		if err != nil {
			return record, err
		}
		return record, checkLoaded(meta, record)
	}
	switch definition.Key {
	case "artifact_create", "artifact_edit":
		var result struct {
			Artifact agentsdk.ConversationArtifact `json:"artifact"`
		}
		if err = decodeArtifactToolResult(execution.Result.Content, &result); err != nil {
			return nil, err
		}
		if execution.Result.ResourceID != result.Artifact.ID {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
		if definition.Key == "artifact_create" && !deliveryRead {
			// A creation receipt becomes a reference to a saved resource. Its
			// later disclosure also requires read access to that exact version.
			read, _ := artifactTool("artifact_read")
			request.Definition = read
			arguments, marshalErr := marshalConversationJSONText(map[string]any{"id": result.Artifact.ID, "version": result.Artifact.Version})
			if marshalErr != nil {
				return nil, marshalErr
			}
			request.Call = agentsdk.ConversationToolCall{ID: execution.Call.ID, Name: read.Key, Arguments: arguments}
			decision, err := audit.s.authorizeConversationTool(ctx, policy, request)
			if err != nil {
				return nil, err
			}
			if !decision.Granted {
				return nil, conversationFailure("forbidden", "tool_access_denied")
			}
		}
		if _, err = check(result.Artifact); err != nil {
			return nil, err
		}
	case "artifact_read":
		var result agentsdk.ConversationArtifactReadResult
		var args agentsdk.ConversationArtifactRead
		if err = decodeArtifactToolResult(execution.Result.Content, &result); err != nil || json.Unmarshal([]byte(execution.Call.Arguments), &args) != nil {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
		if args.ID != result.Artifact.ID || args.Version != 0 && args.Version != result.Artifact.Version {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
		record, err := check(result.Artifact)
		if err != nil {
			return nil, err
		}
		content, err := audit.s.artifactContent(ctx, record, audit.a)
		if err != nil {
			return nil, err
		}
		expected, err := artifactReadPage(agentsdk.ConversationArtifactVersion{Artifact: record.Artifact, Content: content}, args)
		if err != nil || mustConversationDigest(expected) != mustConversationDigest(result) {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
	case "artifact_list", "artifact_versions":
		var items []agentsdk.ConversationArtifact
		if definition.Key == "artifact_list" {
			var page agentsdk.ConversationArtifactPage
			err = decodeArtifactToolResult(execution.Result.Content, &page)
			items = page.Items
		} else {
			var page agentsdk.ConversationArtifactVersions
			err = decodeArtifactToolResult(execution.Result.Content, &page)
			items = page.Items
		}
		if err != nil || len(items) > 50 {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
		part, batchErr := newConversationArtifactReceiptBatch(audit.s, audit.state.repositoryCapabilities().content, audit.state.options, audit, audit.a).Authorize(ctx, items)
		if batchErr != nil {
			return nil, batchErr
		}
		roots = mergeConversationSources(roots, part)
	case "artifact_export":
		var result struct {
			Export agentsdk.ConversationArtifactExport `json:"export"`
		}
		var args struct {
			ID      string `json:"id"`
			Version int64  `json:"version"`
			Format  string `json:"format"`
		}
		if err = decodeArtifactToolResult(execution.Result.Content, &result); err != nil || json.Unmarshal([]byte(execution.Call.Arguments), &args) != nil || args.ID != result.Export.ArtifactID || args.Version != result.Export.Version || args.Format != result.Export.Format || execution.Result.ResourceID != args.ID {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
		repo, accessErr := audit.s.artifactAccess(ctx, audit.a, "artifact_read", map[string]any{"id": args.ID, "version": args.Version})
		if accessErr != nil {
			return nil, accessErr
		}
		metadata, err := repo.ArtifactExport(ctx, result.Export.ID, audit.a)
		if err != nil {
			return nil, err
		}
		if result.Export.Downloads != 0 || result.Export.LastDownloadedAt != nil {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
		metadata.Downloads, metadata.LastDownloadedAt = 0, nil
		if mustConversationDigest(metadata) != mustConversationDigest(result.Export) {
			return nil, conversationFailure("conflict", "artifact_result_invalid")
		}
		record, err := repo.ArtifactRecord(ctx, args.ID, args.Version, audit.a)
		if err != nil {
			return nil, err
		}
		if err = checkLoaded(record.Artifact, record); err != nil {
			return nil, err
		}
	}
	// Preserve this exact access dependency in summaries and derived replies,
	// including owner-created content without an underlying product source.
	if owner.ConversationID != "" && owner.RunID != "" {
		roots = mergeConversationSources(roots, []agentsdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: execution.Step + 2}})
	}
	return roots, nil
}

var _ agentsdk.ConversationToolResultAuthorizer = (*PersonalConversationHost)(nil)
