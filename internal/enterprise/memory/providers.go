package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type PersonalRepository interface {
	Memories(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error)
	RecallMemories(context.Context, PersonalRecallQuery, agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error)
}

type PersonalRecallQuery struct {
	ProjectID, ConversationID, TaskID string
	ProjectOnly                       bool
	ObservedAt                        time.Time
}

// CandidateBatchWriter persists one planned candidate collection. A concrete
// owner must not implement this by looping over WriteMemory.
type CandidateBatchWriter interface {
	WriteMemoryCandidates(context.Context, []agentsdk.ConversationMemoryWrite, agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error)
}

type HistoryQuery struct {
	Terms                 []string
	ExcludeConversationID string
	Limit                 int
	IncludeRecent         bool
}

// HistoryRepository is the collection retrieval port of the History owner.
// All query terms and the optional recent pool are resolved in one repository
// call; the Provider never paginates through a single-query method in a loop.
type HistoryRepository interface {
	MemoryHistory(context.Context, HistoryQuery, agentsdk.ConversationAuthority) ([]agentsdk.ConversationHistoryHit, error)
}

type PersonalProvider struct {
	repository PersonalRepository
	ranker     agentsdk.MemoryContextRanker
	clock      Clock
}

type HistoryProvider struct {
	repository HistoryRepository
	semantic   bool
}

func NewPersonalProvider(repository PersonalRepository, ranker agentsdk.MemoryContextRanker, clock Clock) (*PersonalProvider, error) {
	if repository == nil || clock == nil {
		return nil, fmt.Errorf("Enterprise Personal Memory Provider dependencies are incomplete")
	}
	return &PersonalProvider{repository: repository, ranker: ranker, clock: clock}, nil
}

func NewHistoryProvider(repository HistoryRepository, semantic bool) (*HistoryProvider, error) {
	if repository == nil {
		return nil, fmt.Errorf("Enterprise History Memory Provider repository is required")
	}
	return &HistoryProvider{repository: repository, semantic: semantic}, nil
}

func NewDefaultProviders(repository PersonalRepository, ranker agentsdk.MemoryContextRanker, clock Clock) ([]agentsdk.MemoryContextProvider, error) {
	personal, err := NewPersonalProvider(repository, ranker, clock)
	if err != nil {
		return nil, err
	}
	providers := []agentsdk.MemoryContextProvider{personal}
	if historyRepository, ok := repository.(HistoryRepository); ok {
		history, historyErr := NewHistoryProvider(historyRepository, ranker != nil)
		if historyErr != nil {
			return nil, historyErr
		}
		providers = append(providers, history)
	}
	return providers, nil
}

func (provider *PersonalProvider) MemorySourceBatchReader() SourceBatchReader {
	if provider == nil {
		return nil
	}
	reader, _ := provider.repository.(SourceBatchReader)
	return reader
}

func (provider *HistoryProvider) ResolveMemoryContext(ctx context.Context, request agentsdk.MemoryContextRequest) (agentsdk.MemoryContextResult, error) {
	result := agentsdk.MemoryContextResult{ProviderKey: agentsdk.AgentMemoryProviderHistory, Revision: hashBytes([]byte("null"))}
	if provider == nil || provider.repository == nil || !request.Policy.ReferenceHistory || request.Preference.ProjectOnly {
		return result, nil
	}
	terms := historyQueries(request.Query)
	includeRecent := provider.semantic && agentsdk.EffectiveAgentMemoryRetrievalMode(request.Policy, request.Preference) == agentsdk.AgentMemoryRetrievalHybrid
	if len(terms) == 0 && !includeRecent {
		return result, nil
	}
	authority := requestAuthority(request)
	hits, err := provider.repository.MemoryHistory(ctx, HistoryQuery{
		Terms: terms, ExcludeConversationID: request.ConversationID,
		Limit: agentsdk.AgentMemoryMaxRankItems, IncludeRecent: includeRecent,
	}, authority)
	if err != nil {
		return agentsdk.MemoryContextResult{}, fmt.Errorf("read Enterprise History Memory collection: %w", err)
	}
	seen := make(map[string]struct{}, len(hits))
	result.Items = make([]agentsdk.MemoryContextItem, 0, min(len(hits), agentsdk.AgentMemoryMaxRankItems))
	for _, hit := range hits {
		key := hit.ConversationID + "\x00" + hit.MessageID
		if _, duplicate := seen[key]; duplicate || hit.Role != "user" && hit.Role != "assistant" || hit.ConversationID == request.ConversationID || strings.TrimSpace(hit.Excerpt) == "" {
			continue
		}
		seen[key] = struct{}{}
		relevance := 0.0
		lowerExcerpt := strings.ToLower(hit.Excerpt)
		for _, term := range terms {
			if strings.Contains(lowerExcerpt, strings.ToLower(term)) {
				relevance = max(relevance, historyRelevance(term))
			}
		}
		result.Items = append(result.Items, agentsdk.MemoryContextItem{
			ID: "history_" + hashText(key)[:32], ProviderKey: agentsdk.AgentMemoryProviderHistory, Revision: strconv.FormatInt(hit.Seq, 10),
			Kind: "conversation_history", Scope: agentsdk.ConversationMemoryScopeTenant, Title: "Related historical " + hit.Role + " message", Content: hit.Excerpt,
			Status: agentsdk.AgentMemoryStatusActive, Importance: 0.4, Confidence: 1, Relevance: relevance, UpdatedAt: hit.CreatedAt,
			Source: agentsdk.AgentMemorySource{
				ProviderKey: agentsdk.AgentMemoryProviderHistory, SourceID: hit.MessageID, SourceRevision: strconv.FormatInt(hit.Seq, 10),
				Kind: "conversation_message", URI: "conversation://" + hit.ConversationID + "/messages/" + hit.MessageID, CapturedAt: hit.CreatedAt,
			},
		})
		if len(result.Items) == agentsdk.AgentMemoryMaxRankItems {
			break
		}
	}
	result.Revision, err = providerRevision(result.Items)
	if err != nil {
		return agentsdk.MemoryContextResult{}, fmt.Errorf("hash Enterprise History Memory result: %w", err)
	}
	return result, nil
}

func (provider *PersonalProvider) ResolveMemoryContext(ctx context.Context, request agentsdk.MemoryContextRequest) (agentsdk.MemoryContextResult, error) {
	result := agentsdk.MemoryContextResult{ProviderKey: agentsdk.AgentMemoryProviderPersonal, Revision: hashBytes([]byte("null"))}
	if provider == nil || provider.repository == nil || !request.Policy.ReferenceSaved {
		return result, nil
	}
	memories, err := provider.repository.RecallMemories(ctx, PersonalRecallQuery{
		ProjectID: request.ProjectID, ConversationID: request.ConversationID, TaskID: request.TaskID,
		ProjectOnly: request.Preference.ProjectOnly, ObservedAt: provider.clock.Now().UTC(),
	}, requestAuthority(request))
	if err != nil {
		return agentsdk.MemoryContextResult{}, fmt.Errorf("read Enterprise Personal Memory collection: %w", err)
	}
	result.Items = make([]agentsdk.MemoryContextItem, 0, len(memories))
	for _, value := range memories {
		memory := Normalize(value)
		status := memory.Status
		if !memory.Enabled && status == agentsdk.AgentMemoryStatusActive {
			status = agentsdk.AgentMemoryStatusRetracted
		}
		scopeID := ""
		switch memory.Scope.Kind {
		case agentsdk.ConversationMemoryScopeProject:
			scopeID = memory.Scope.ProjectID
		case agentsdk.ConversationMemoryScopeConversation:
			scopeID = memory.Scope.ConversationID
		case agentsdk.ConversationMemoryScopeTask:
			scopeID = memory.Scope.TaskID
		}
		importance := memory.Importance
		if importance == 0 {
			switch memory.Kind {
			case agentsdk.ConversationMemoryKindUserPreference:
				importance = 0.8
			case agentsdk.ConversationMemoryKindProjectFact:
				importance = 0.65
			default:
				importance = 0.5
			}
		}
		confidence := memory.Confidence
		if confidence == 0 {
			confidence = 0.75
		}
		source := agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderPersonal, SourceID: memory.ID, SourceRevision: strconv.FormatInt(memory.Revision, 10), Kind: "saved_memory"}
		if memory.Source != nil {
			source.CapturedAt = memory.Source.CapturedAt
			switch {
			case memory.Source.MessageID != "":
				source.SourceID = memory.Source.MessageID
				source.URI = "conversation://" + memory.Source.ConversationID + "/messages/" + memory.Source.MessageID
			case memory.Source.ConversationID != "":
				source.URI = "conversation://" + memory.Source.ConversationID
			}
		}
		result.Items = append(result.Items, agentsdk.MemoryContextItem{
			ID: memory.ID, ProviderKey: agentsdk.AgentMemoryProviderPersonal, Revision: strconv.FormatInt(memory.Revision, 10),
			Kind: memory.Kind, Scope: memory.Scope.Kind, ScopeID: scopeID, Title: memory.Title, Content: memory.Content,
			AppliesTo: append([]string(nil), memory.AppliesTo...), SupersedesID: memory.SupersedesID, Status: status,
			DoNotMention: memory.DoNotMention, Importance: importance, Confidence: confidence, Uncertainty: memory.Uncertainty,
			ValidFrom: cloneTime(memory.ValidFrom), ValidUntil: cloneTime(memory.ValidUntil), LastVerifiedAt: cloneTime(memory.LastVerifiedAt),
			Source: source, UpdatedAt: memory.UpdatedAt,
		})
	}
	result.Revision, err = providerRevision(result.Items)
	if err != nil {
		return agentsdk.MemoryContextResult{}, fmt.Errorf("hash Enterprise Personal Memory result: %w", err)
	}
	return result, nil
}

func requestAuthority(request agentsdk.MemoryContextRequest) agentsdk.ConversationAuthority {
	return agentsdk.ConversationAuthority{
		Known: true, RuntimeID: strings.TrimSpace(request.RuntimeID), TenantID: strings.TrimSpace(request.TenantID),
		UserID: strings.TrimSpace(request.UserID), RoleKey: strings.TrimSpace(request.RoleKey),
	}
}

func historyQueries(value string) []string {
	terms := memoryTerms(value)
	sort.SliceStable(terms, func(i, j int) bool { return len([]rune(terms[i])) > len([]rune(terms[j])) })
	out := make([]string, 0, 4)
	seen := map[string]struct{}{}
	appendQuery := func(value string) {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value == "" || len([]rune(value)) < 2 || len(value) > 256 || len(out) == 4 {
			return
		}
		if _, duplicate := seen[key]; duplicate {
			return
		}
		seen[key] = struct{}{}
		out = append(out, value)
	}
	for _, term := range terms {
		runes := []rune(term)
		if len(runes) <= 24 {
			appendQuery(term)
			continue
		}
		appendQuery(string(runes[:8]))
		appendQuery(string(runes[len(runes)/2-4 : len(runes)/2+4]))
		appendQuery(string(runes[len(runes)-8:]))
	}
	return out
}

func historyRelevance(value string) float64 {
	return min(0.85, 0.45+float64(min(16, len([]rune(value))))/40)
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := value.UTC()
	return &cloned
}

func providerRevision(items []agentsdk.MemoryContextItem) (string, error) {
	raw, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("encode Memory provider revision: %w", err)
	}
	return hashBytes(raw), nil
}

func hashText(value string) string { return hashBytes([]byte(value)) }

func hashBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func memoryTerms(value string) []string {
	return strings.FieldsFunc(value, func(char rune) bool { return !unicode.IsLetter(char) && !unicode.IsNumber(char) })
}
