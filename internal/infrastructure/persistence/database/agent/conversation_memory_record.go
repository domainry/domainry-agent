package agent

import (
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

const conversationMemoryPayloadVersion = 1

// conversationMemoryPayload is the cold value portion of the current Memory
// projection. Mutable eligibility, lineage, scope, revision and time facts are
// owned only by physical columns so query/CAS/recovery never has two sources of
// truth to keep in sync.
type conversationMemoryPayload struct {
	PayloadVersion uint32                                 `json:"payload_version"`
	Title          string                                 `json:"title"`
	Content        string                                 `json:"content"`
	AppliesTo      []string                               `json:"applies_to"`
	Correction     *agentsdk.ConversationMemoryCorrection `json:"correction,omitempty"`
	Uncertainty    string                                 `json:"uncertainty,omitempty"`
}

// conversationMemoryRecord is the query/CAS/recovery projection for a saved
// Memory. Title, content, correction and other whole-value data stay in the
// durable JSON snapshot; fields used to select, rank, revoke or supersede a
// Memory are physical. The JSON payload owns only cold value fields.
type conversationMemoryRecord struct {
	ownerKey              string
	memoryID              string
	kind                  string
	enabled               bool
	status                string
	scopeKind             string
	scopeKey              string
	doNotMention          bool
	importance            float64
	confidence            float64
	supersedesID          string
	validFrom             int64
	validUntil            int64
	lastVerifiedAt        int64
	sourceKind            string
	sourceProvider        string
	sourceID              string
	sourceRevision        string
	sourceURI             string
	sourceConversationID  string
	sourceMessageID       string
	sourceRunID           string
	sourceTaskID          string
	sourceArtifactID      string
	sourceArtifactVersion int64
	sourceFeedbackID      string
	sourceCapturedAt      int64
	revision              int64
	createdAt             int64
	updatedAt             int64
	payload               []byte
}

var conversationMemoryRecordColumns = []string{
	"owner_key", "memory_id", "kind", "enabled", "status", "scope_kind", "scope_key",
	"do_not_mention", "importance", "confidence", "supersedes_id", "valid_from", "valid_until", "last_verified_at",
	"source_kind", "source_provider_key", "source_id", "source_revision", "source_captured_at",
	"source_uri", "source_conversation_id", "source_message_id", "source_run_id", "source_task_id",
	"source_artifact_id", "source_artifact_version", "source_feedback_id",
	"revision", "created_at", "updated_at", "payload_json",
}

type conversationMemoryScanner interface {
	Scan(...any) error
}

func scanConversationMemoryRecord(scanner conversationMemoryScanner) (conversationMemoryRecord, error) {
	var record conversationMemoryRecord
	err := scanner.Scan(
		&record.ownerKey, &record.memoryID, &record.kind, &record.enabled, &record.status, &record.scopeKind, &record.scopeKey,
		&record.doNotMention, &record.importance, &record.confidence, &record.supersedesID, &record.validFrom, &record.validUntil, &record.lastVerifiedAt,
		&record.sourceKind, &record.sourceProvider, &record.sourceID, &record.sourceRevision, &record.sourceCapturedAt,
		&record.sourceURI, &record.sourceConversationID, &record.sourceMessageID, &record.sourceRunID, &record.sourceTaskID,
		&record.sourceArtifactID, &record.sourceArtifactVersion, &record.sourceFeedbackID,
		&record.revision, &record.createdAt, &record.updatedAt, &record.payload,
	)
	if err != nil {
		return conversationMemoryRecord{}, err
	}
	return record, nil
}

func newConversationMemoryRecord(owner string, memory agentsdk.ConversationMemory) (conversationMemoryRecord, error) {
	payload, err := marshalDurableJSON(conversationMemoryPayload{
		PayloadVersion: conversationMemoryPayloadVersion,
		Title:          memory.Title,
		Content:        memory.Content,
		AppliesTo:      append([]string(nil), memory.AppliesTo...),
		Correction:     cloneConversationMemoryCorrection(memory.Correction),
		Uncertainty:    memory.Uncertainty,
	})
	if err != nil {
		return conversationMemoryRecord{}, fmt.Errorf("encode Conversation Memory %q: %w", memory.ID, err)
	}
	record := projectConversationMemoryRecord(owner, memory)
	record.payload = payload
	return record, nil
}

func projectConversationMemoryRecord(owner string, memory agentsdk.ConversationMemory) conversationMemoryRecord {
	record := conversationMemoryRecord{
		ownerKey:       owner,
		memoryID:       memory.ID,
		kind:           memory.Kind,
		enabled:        memory.Enabled,
		status:         memory.Status,
		scopeKind:      memory.Scope.Kind,
		scopeKey:       conversationMemoryScopeKey(memory.Scope),
		doNotMention:   memory.DoNotMention,
		importance:     memory.Importance,
		confidence:     memory.Confidence,
		supersedesID:   memory.SupersedesID,
		validFrom:      conversationMemoryOptionalTime(memory.ValidFrom),
		validUntil:     conversationMemoryOptionalTime(memory.ValidUntil),
		lastVerifiedAt: conversationMemoryOptionalTime(memory.LastVerifiedAt),
		revision:       memory.Revision,
		createdAt:      conversationMemoryTime(memory.CreatedAt),
		updatedAt:      conversationMemoryTime(memory.UpdatedAt),
	}
	if memory.Source != nil {
		record.sourceKind = memory.Source.Kind
		record.sourceProvider = memory.Source.ProviderKey
		record.sourceID = memory.Source.SourceID
		record.sourceRevision = memory.Source.SourceRevision
		record.sourceURI = memory.Source.URI
		record.sourceConversationID = memory.Source.ConversationID
		record.sourceMessageID = memory.Source.MessageID
		record.sourceRunID = memory.Source.RunID
		record.sourceTaskID = memory.Source.TaskID
		record.sourceArtifactID = memory.Source.ArtifactID
		record.sourceArtifactVersion = memory.Source.ArtifactVersion
		record.sourceFeedbackID = memory.Source.FeedbackID
		record.sourceCapturedAt = conversationMemoryTime(memory.Source.CapturedAt)
	}
	return record
}

func (record conversationMemoryRecord) values() []any {
	return []any{
		record.ownerKey, record.memoryID, record.kind, record.enabled, record.status, record.scopeKind, record.scopeKey,
		record.doNotMention, record.importance, record.confidence, record.supersedesID, record.validFrom, record.validUntil, record.lastVerifiedAt,
		record.sourceKind, record.sourceProvider, record.sourceID, record.sourceRevision, record.sourceCapturedAt,
		record.sourceURI, record.sourceConversationID, record.sourceMessageID, record.sourceRunID, record.sourceTaskID,
		record.sourceArtifactID, record.sourceArtifactVersion, record.sourceFeedbackID,
		record.revision, record.createdAt, record.updatedAt, record.payload,
	}
}

func (record conversationMemoryRecord) apply(builder *query.UpdateBuilder) *query.UpdateBuilder {
	return builder.
		Set("kind", record.kind).
		Set("enabled", record.enabled).
		Set("status", record.status).
		Set("scope_kind", record.scopeKind).
		Set("scope_key", record.scopeKey).
		Set("do_not_mention", record.doNotMention).
		Set("importance", record.importance).
		Set("confidence", record.confidence).
		Set("supersedes_id", record.supersedesID).
		Set("valid_from", record.validFrom).
		Set("valid_until", record.validUntil).
		Set("last_verified_at", record.lastVerifiedAt).
		Set("source_kind", record.sourceKind).
		Set("source_provider_key", record.sourceProvider).
		Set("source_id", record.sourceID).
		Set("source_revision", record.sourceRevision).
		Set("source_captured_at", record.sourceCapturedAt).
		Set("source_uri", record.sourceURI).
		Set("source_conversation_id", record.sourceConversationID).
		Set("source_message_id", record.sourceMessageID).
		Set("source_run_id", record.sourceRunID).
		Set("source_task_id", record.sourceTaskID).
		Set("source_artifact_id", record.sourceArtifactID).
		Set("source_artifact_version", record.sourceArtifactVersion).
		Set("source_feedback_id", record.sourceFeedbackID).
		Set("revision", record.revision).
		Set("created_at", record.createdAt).
		Set("updated_at", record.updatedAt).
		Set("payload_json", record.payload)
}

func (record conversationMemoryRecord) memory() (agentsdk.ConversationMemory, error) {
	var payload conversationMemoryPayload
	if err := unmarshalDurableJSON(record.payload, &payload); err != nil {
		return agentsdk.ConversationMemory{}, fmt.Errorf("decode Conversation Memory %q: %w", record.memoryID, err)
	}
	if payload.PayloadVersion != conversationMemoryPayloadVersion || record.ownerKey == "" || record.memoryID == "" || record.revision < 1 || record.createdAt <= 0 || record.updatedAt < record.createdAt {
		return agentsdk.ConversationMemory{}, conversationError("conflict", "memory_projection_drift")
	}
	scope, ok := conversationMemoryScopeFromProjection(record.scopeKind, record.scopeKey)
	if !ok {
		return agentsdk.ConversationMemory{}, conversationError("conflict", "memory_projection_drift")
	}
	source, ok := conversationMemorySourceFromProjection(record)
	if !ok {
		return agentsdk.ConversationMemory{}, conversationError("conflict", "memory_projection_drift")
	}
	memory := normalizeStoredConversationMemory(agentsdk.ConversationMemory{
		ID: record.memoryID, Kind: record.kind, Title: payload.Title, Content: payload.Content,
		Enabled: record.enabled, Status: record.status, DoNotMention: record.doNotMention,
		Scope: scope, AppliesTo: append([]string(nil), payload.AppliesTo...), Source: source,
		Correction: cloneConversationMemoryCorrection(payload.Correction), Uncertainty: payload.Uncertainty,
		Importance: record.importance, Confidence: record.confidence, SupersedesID: record.supersedesID,
		ValidFrom: conversationMemoryOptionalTimeFromMillis(record.validFrom), ValidUntil: conversationMemoryOptionalTimeFromMillis(record.validUntil),
		LastVerifiedAt: conversationMemoryOptionalTimeFromMillis(record.lastVerifiedAt), Revision: record.revision,
		CreatedAt: time.UnixMilli(record.createdAt).UTC(), UpdatedAt: time.UnixMilli(record.updatedAt).UTC(),
	})
	expected := projectConversationMemoryRecord(record.ownerKey, memory)
	if record.memoryID != expected.memoryID || record.kind != expected.kind || record.enabled != expected.enabled ||
		record.status != expected.status || record.scopeKind != expected.scopeKind || record.scopeKey != expected.scopeKey ||
		record.doNotMention != expected.doNotMention || record.importance != expected.importance || record.confidence != expected.confidence ||
		record.supersedesID != expected.supersedesID || record.validFrom != expected.validFrom || record.validUntil != expected.validUntil ||
		record.lastVerifiedAt != expected.lastVerifiedAt || record.sourceKind != expected.sourceKind || record.sourceProvider != expected.sourceProvider ||
		record.sourceID != expected.sourceID || record.sourceRevision != expected.sourceRevision || record.sourceCapturedAt != expected.sourceCapturedAt ||
		record.sourceURI != expected.sourceURI || record.sourceConversationID != expected.sourceConversationID || record.sourceMessageID != expected.sourceMessageID ||
		record.sourceRunID != expected.sourceRunID || record.sourceTaskID != expected.sourceTaskID || record.sourceArtifactID != expected.sourceArtifactID ||
		record.sourceArtifactVersion != expected.sourceArtifactVersion || record.sourceFeedbackID != expected.sourceFeedbackID ||
		record.revision != expected.revision || record.createdAt != expected.createdAt || record.updatedAt != expected.updatedAt {
		return agentsdk.ConversationMemory{}, conversationError("conflict", "memory_projection_drift")
	}
	return memory, nil
}

func cloneConversationMemoryCorrection(value *agentsdk.ConversationMemoryCorrection) *agentsdk.ConversationMemoryCorrection {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func conversationMemoryScopeFromProjection(kind, key string) (agentsdk.ConversationMemoryScope, bool) {
	scope := agentsdk.ConversationMemoryScope{Kind: kind}
	switch kind {
	case agentsdk.ConversationMemoryScopeTenant:
		return scope, key == ""
	case agentsdk.ConversationMemoryScopeProject:
		scope.ProjectID = key
	case agentsdk.ConversationMemoryScopeConversation:
		scope.ConversationID = key
	case agentsdk.ConversationMemoryScopeTask:
		scope.TaskID = key
	default:
		return agentsdk.ConversationMemoryScope{}, false
	}
	return scope, key != ""
}

func conversationMemorySourceFromProjection(record conversationMemoryRecord) (*agentsdk.ConversationMemorySource, bool) {
	present := record.sourceKind != "" || record.sourceProvider != "" || record.sourceID != "" || record.sourceRevision != "" || record.sourceURI != "" ||
		record.sourceConversationID != "" || record.sourceMessageID != "" || record.sourceRunID != "" || record.sourceTaskID != "" ||
		record.sourceArtifactID != "" || record.sourceArtifactVersion != 0 || record.sourceFeedbackID != "" || record.sourceCapturedAt != 0
	if !present {
		return nil, true
	}
	if record.sourceKind == "" {
		return nil, false
	}
	return &agentsdk.ConversationMemorySource{
		Kind: record.sourceKind, ProviderKey: record.sourceProvider, SourceID: record.sourceID, SourceRevision: record.sourceRevision,
		URI: record.sourceURI, ConversationID: record.sourceConversationID, MessageID: record.sourceMessageID, RunID: record.sourceRunID,
		TaskID: record.sourceTaskID, ArtifactID: record.sourceArtifactID, ArtifactVersion: record.sourceArtifactVersion,
		FeedbackID: record.sourceFeedbackID, CapturedAt: time.UnixMilli(record.sourceCapturedAt).UTC(),
	}, true
}

func conversationMemoryScopeKey(scope agentsdk.ConversationMemoryScope) string {
	switch scope.Kind {
	case agentsdk.ConversationMemoryScopeProject:
		return scope.ProjectID
	case agentsdk.ConversationMemoryScopeConversation:
		return scope.ConversationID
	case agentsdk.ConversationMemoryScopeTask:
		return scope.TaskID
	default:
		return ""
	}
}

func conversationMemoryOptionalTime(value *time.Time) int64 {
	if value == nil {
		return 0
	}
	return conversationMemoryTime(*value)
}

func conversationMemoryOptionalTimeFromMillis(value int64) *time.Time {
	if value == 0 {
		return nil
	}
	result := time.UnixMilli(value).UTC()
	return &result
}

func conversationMemoryTime(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UTC().UnixMilli()
}
