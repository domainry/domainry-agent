package memory

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

var (
	ErrSourceValidationUnavailable = errors.New("Enterprise Memory source validation unavailable")
	ErrSourceRevoked               = errors.New("Enterprise Memory source revoked")
	ErrSourceUnverifiable          = errors.New("Enterprise Memory source unverifiable")
)

// SourceQuery addresses one item from an immutable Memory Snapshot.
type SourceQuery struct {
	Authority agentsdk.ConversationAuthority
	Item      agentsdk.MemoryContextItem
}

// SourceResult preserves input order. Exactly one source-owned value is
// populated for a successful built-in provider result.
type SourceResult struct {
	Query   SourceQuery
	Memory  *agentsdk.ConversationMemory
	Message *agentsdk.ConversationMessage
	Err     error
}

// SourceBatchReader resolves all current source facts in one collection
// boundary. Implementations must not loop over single-record repository calls.
type SourceBatchReader interface {
	ConversationMemorySources(context.Context, []SourceQuery) ([]SourceResult, error)
}

// DerivedSourceResult preserves the input collection identity and returns the
// current upstream Conversation Run, when the validated Task/Artifact/Feedback
// source itself was derived from one. Product records remain owned by the
// Enterprise store; the Harness only receives the resulting lineage proof.
type DerivedSourceResult struct {
	Query    SourceLineage
	Upstream SourceLineage
	Err      error
}

// DerivedSourceBatchReader validates Task, Artifact and Feedback lineage as a
// collection. Implementations use typed physical identity columns and fixed
// set reads; decoding a payload JSON or calling a singular repository method
// in a loop is not a valid implementation.
type DerivedSourceBatchReader interface {
	ConversationMemoryDerivedSources(context.Context, agentsdk.ConversationAuthority, []SourceLineage) ([]DerivedSourceResult, error)
}

// SourceLineage is the Enterprise-owned transmission lineage that must be
// authorized after direct item/revision validation and before Model admission.
type SourceLineage struct {
	ConversationID  string
	RunID           string
	TaskID          string
	ArtifactID      string
	ArtifactVersion int64
	FeedbackID      string
}

// ProviderSourceOwner is implemented by Project/Knowledge/business Memory
// owners. Its method signature uses only public SDK types so a host can satisfy
// it without importing this internal package. Validation receives the complete
// provider item collection once; it must not loop over a single-source API.
type ProviderSourceOwner interface {
	MemoryContextProviderKey() string
	ValidateMemoryContextSources(context.Context, []agentsdk.MemoryContextItem, agentsdk.ConversationAuthority, time.Time) error
}

func (lineage SourceLineage) Empty() bool {
	return lineage.ConversationID == "" && lineage.RunID == "" && lineage.TaskID == "" && lineage.ArtifactID == "" && lineage.ArtifactVersion == 0 && lineage.FeedbackID == ""
}

// ValidateSnapshotSources rechecks the current item and direct source records
// for a frozen Snapshot as one batch. It never replaces Snapshot content. A
// caller must authorize every returned derived lineage before using the same
// Snapshot in a Model Effect.
func ValidateSnapshotSources(ctx context.Context, reader SourceBatchReader, authority agentsdk.ConversationAuthority, snapshot *agentsdk.MemoryContextSnapshot, observedAt time.Time) ([]SourceLineage, error) {
	return ValidateSnapshotSourcesWithOwners(ctx, reader, nil, authority, snapshot, observedAt)
}

func ValidateSnapshotSourcesWithOwners(ctx context.Context, reader SourceBatchReader, owners []ProviderSourceOwner, authority agentsdk.ConversationAuthority, snapshot *agentsdk.MemoryContextSnapshot, observedAt time.Time) ([]SourceLineage, error) {
	if snapshot == nil || len(snapshot.Items) == 0 {
		return nil, nil
	}
	if !authority.Known || observedAt.IsZero() {
		return nil, ErrSourceValidationUnavailable
	}
	builtInQueries := make([]SourceQuery, 0, len(snapshot.Items))
	externalItems := map[string][]agentsdk.MemoryContextItem{}
	for _, item := range snapshot.Items {
		switch item.ProviderKey {
		case agentsdk.AgentMemoryProviderPersonal, agentsdk.AgentMemoryProviderHistory:
			builtInQueries = append(builtInQueries, SourceQuery{Authority: authority, Item: item})
		default:
			externalItems[item.ProviderKey] = append(externalItems[item.ProviderKey], item)
		}
	}
	lineages := make([]SourceLineage, 0, len(builtInQueries))
	if len(builtInQueries) != 0 {
		if reader == nil {
			return nil, ErrSourceValidationUnavailable
		}
		results, err := reader.ConversationMemorySources(ctx, builtInQueries)
		if err != nil {
			return nil, fmt.Errorf("read Enterprise Memory source collection: %w", err)
		}
		validated, validateErr := validateBuiltInSources(builtInQueries, results, observedAt)
		if validateErr != nil {
			return nil, validateErr
		}
		lineages = append(lineages, validated...)
	}
	if len(externalItems) != 0 {
		if err := validateExternalSources(ctx, owners, externalItems, authority, observedAt); err != nil {
			return nil, err
		}
	}
	return validateDerivedSources(ctx, reader, authority, lineages)
}

func validateDerivedSources(ctx context.Context, reader SourceBatchReader, authority agentsdk.ConversationAuthority, lineages []SourceLineage) ([]SourceLineage, error) {
	directRuns := make([]SourceLineage, 0, len(lineages))
	derived := make([]SourceLineage, 0, len(lineages))
	for _, lineage := range lineages {
		if lineage.TaskID == "" && lineage.ArtifactID == "" && lineage.ArtifactVersion == 0 && lineage.FeedbackID == "" {
			if lineage.RunID != "" {
				directRuns = append(directRuns, lineage)
			}
			continue
		}
		derived = append(derived, lineage)
	}
	if len(derived) == 0 {
		return directRuns, nil
	}
	validator, ok := reader.(DerivedSourceBatchReader)
	if !ok {
		return nil, ErrSourceValidationUnavailable
	}
	results, err := validator.ConversationMemoryDerivedSources(ctx, authority, derived)
	if err != nil {
		return nil, fmt.Errorf("read Enterprise Memory derived source collection: %w", err)
	}
	if len(results) != len(derived) {
		return nil, ErrSourceValidationUnavailable
	}
	for index, result := range results {
		if !reflect.DeepEqual(result.Query, derived[index]) {
			return nil, fmt.Errorf("%w: derived result identity at index %d", ErrSourceValidationUnavailable, index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("%w: derived source %d: %w", ErrSourceRevoked, index, result.Err)
		}
		if result.Upstream.RunID != "" {
			if result.Upstream.ConversationID == "" || !result.Upstream.Empty() && (result.Upstream.TaskID != "" || result.Upstream.ArtifactID != "" || result.Upstream.ArtifactVersion != 0 || result.Upstream.FeedbackID != "") {
				return nil, fmt.Errorf("%w: derived upstream at index %d", ErrSourceValidationUnavailable, index)
			}
			directRuns = append(directRuns, result.Upstream)
		}
	}
	return directRuns, nil
}

func validateBuiltInSources(queries []SourceQuery, results []SourceResult, observedAt time.Time) ([]SourceLineage, error) {
	if len(results) != len(queries) {
		return nil, ErrSourceValidationUnavailable
	}
	lineages := make([]SourceLineage, 0, len(results))
	for index, result := range results {
		if !reflect.DeepEqual(result.Query, queries[index]) {
			return nil, fmt.Errorf("%w: result identity at index %d", ErrSourceValidationUnavailable, index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("validate Enterprise Memory source %d: %w", index, result.Err)
		}
		item := queries[index].Item
		switch item.ProviderKey {
		case agentsdk.AgentMemoryProviderPersonal:
			if result.Memory == nil || result.Message != nil || item.Revision != strconv.FormatInt(result.Memory.Revision, 10) || item.Source.SourceRevision != item.Revision || !activeMemoryAt(*result.Memory, observedAt) {
				return nil, fmt.Errorf("%w: Personal item %q", ErrSourceRevoked, item.ID)
			}
			if source := result.Memory.Source; source != nil {
				lineage := SourceLineage{
					ConversationID: source.ConversationID, RunID: source.RunID, TaskID: source.TaskID,
					ArtifactID: source.ArtifactID, ArtifactVersion: source.ArtifactVersion, FeedbackID: source.FeedbackID,
				}
				if !lineage.Empty() {
					lineages = append(lineages, lineage)
				}
			}
		case agentsdk.AgentMemoryProviderHistory:
			if result.Message == nil || result.Memory != nil || result.Message.Role != "user" && result.Message.Role != "assistant" || item.Revision != strconv.FormatInt(result.Message.Seq, 10) || !historySourceIdentity(item, *result.Message) {
				return nil, fmt.Errorf("%w: History item %q", ErrSourceRevoked, item.ID)
			}
			if result.Message.Role == "assistant" {
				if result.Message.RunID == "" {
					return nil, fmt.Errorf("%w: History item %q has no producing Run", ErrSourceUnverifiable, item.ID)
				}
				lineages = append(lineages, SourceLineage{ConversationID: result.Message.ConversationID, RunID: result.Message.RunID})
			}
		default:
			return nil, fmt.Errorf("%w: provider %q", ErrSourceUnverifiable, item.ProviderKey)
		}
	}
	return lineages, nil
}

func validateExternalSources(ctx context.Context, owners []ProviderSourceOwner, items map[string][]agentsdk.MemoryContextItem, authority agentsdk.ConversationAuthority, observedAt time.Time) error {
	byKey := make(map[string]ProviderSourceOwner, len(owners))
	for _, owner := range owners {
		if owner == nil {
			return ErrSourceValidationUnavailable
		}
		key := strings.TrimSpace(owner.MemoryContextProviderKey())
		if key == "" || key == agentsdk.AgentMemoryProviderPersonal || key == agentsdk.AgentMemoryProviderHistory {
			return ErrSourceValidationUnavailable
		}
		if _, duplicate := byKey[key]; duplicate {
			return fmt.Errorf("%w: duplicate provider source owner %q", ErrSourceValidationUnavailable, key)
		}
		byKey[key] = owner
	}
	type outcome struct {
		key string
		err error
	}
	outcomes := make(chan outcome, len(items))
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for key, providerItems := range items {
		owner := byKey[key]
		if owner == nil {
			return fmt.Errorf("%w: provider %q", ErrSourceUnverifiable, key)
		}
		key, providerItems := key, append([]agentsdk.MemoryContextItem(nil), providerItems...)
		go func() {
			err := owner.ValidateMemoryContextSources(callCtx, providerItems, authority, observedAt)
			outcomes <- outcome{key: key, err: err}
		}()
	}
	var failures []error
	for range items {
		result := <-outcomes
		if result.err != nil {
			cancel()
			failures = append(failures, fmt.Errorf("%w: provider %q: %w", ErrSourceRevoked, result.key, result.err))
		}
	}
	return errors.Join(failures...)
}

func activeMemoryAt(memory agentsdk.ConversationMemory, now time.Time) bool {
	status := strings.TrimSpace(memory.Status)
	if status == "" {
		status = agentsdk.AgentMemoryStatusActive
	}
	if !memory.Enabled || status != agentsdk.AgentMemoryStatusActive || memory.DoNotMention {
		return false
	}
	return (memory.ValidFrom == nil || !now.Before(*memory.ValidFrom)) && (memory.ValidUntil == nil || !now.After(*memory.ValidUntil))
}

func historySourceIdentity(item agentsdk.MemoryContextItem, message agentsdk.ConversationMessage) bool {
	const prefix = "conversation://"
	uri := strings.TrimSpace(item.Source.URI)
	if !strings.HasPrefix(uri, prefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(uri, prefix), "/")
	return len(parts) == 3 && parts[0] == message.ConversationID && parts[1] == "messages" && parts[2] == message.ID && item.Source.SourceID == message.ID
}
