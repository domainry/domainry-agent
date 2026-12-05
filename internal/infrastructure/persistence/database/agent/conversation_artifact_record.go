package agent

import (
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/artifact"
)

var conversationArtifactProjectionColumns = []string{
	"id", "artifact_id", "version", "title", "search_title", "kind", "sha256", "byte_count",
	"source_conversation_id", "source_run_id", "created_at", "updated_at",
}

type conversationArtifactRecord struct {
	physicalID int64
	artifact   agentsdk.ConversationArtifact
}

func newConversationArtifactRecord(value agentsdk.ConversationArtifact) conversationArtifactRecord {
	return conversationArtifactRecord{artifact: value}
}

func scanConversationArtifactRecord(scanner conversationRowScanner) (conversationArtifactRecord, error) {
	var record conversationArtifactRecord
	var artifactID, title, searchTitle, kind, sha256, sourceConversationID, sourceRunID string
	var version, byteCount, createdAt, updatedAt int64
	if err := scanner.Scan(
		&record.physicalID, &artifactID, &version, &title, &searchTitle, &kind, &sha256, &byteCount,
		&sourceConversationID, &sourceRunID, &createdAt, &updatedAt,
	); err != nil {
		return conversationArtifactRecord{}, err
	}
	if record.physicalID < 1 || artifactID == "" || version < 1 || !artifact.ValidTitle(title) || strings.ToLower(title) != searchTitle ||
		kind != "markdown" && kind != "table" && kind != "chart" || !artifactSHA(sha256) || byteCount < 1 || byteCount > artifact.MaxBytes ||
		(sourceRunID != "" && sourceConversationID == "") || createdAt <= 0 || updatedAt < createdAt {
		return conversationArtifactRecord{}, conversationError("unavailable", "artifact_projection_drift")
	}
	record.artifact = agentsdk.ConversationArtifact{
		ID: artifactID, Version: version, Title: title, Kind: kind, SHA256: sha256, Bytes: int(byteCount),
		SourceConversationID: sourceConversationID, SourceRunID: sourceRunID,
		CreatedAt: time.UnixMilli(createdAt).UTC(), UpdatedAt: time.UnixMilli(updatedAt).UTC(),
	}
	return record, nil
}

func (record conversationArtifactRecord) insertValues(owner string) []any {
	artifact := record.artifact
	return []any{
		owner, artifact.ID, artifact.Version, artifact.Title, strings.ToLower(artifact.Title), artifact.Kind, artifact.SHA256, artifact.Bytes,
		artifact.SourceConversationID, artifact.SourceRunID, artifact.CreatedAt.UTC().UnixMilli(), artifact.UpdatedAt.UTC().UnixMilli(),
	}
}

func escapeArtifactTitlePattern(value string) string {
	value = strings.ReplaceAll(value, "~", "~~")
	value = strings.ReplaceAll(value, "%", "~%")
	return strings.ReplaceAll(value, "_", "~_")
}
