package memory

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func (provider *PersonalProvider) SubmitMemoryCandidates(ctx context.Context, request agentsdk.AgentMemoryCandidateRequest) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	writer, ok := provider.repository.(CandidateBatchWriter)
	if !ok {
		return nil, nil
	}
	authority := requestAuthority(request.Context)
	existing, err := provider.repository.Memories(ctx, authority)
	if err != nil {
		return nil, fmt.Errorf("read current Personal Memory candidate set: %w", err)
	}
	receipts := make([]agentsdk.AgentMemoryCandidateReceipt, 0, len(request.Candidates))
	writes := make([]agentsdk.ConversationMemoryWrite, 0, len(request.Candidates))
	type pendingReceipt struct {
		index    int
		memoryID string
	}
	pending := make([]pendingReceipt, 0, len(request.Candidates))
	plannedAt := provider.clock.Now().UTC()
	for _, candidate := range request.Candidates {
		personalCandidate := candidate.Kind == agentsdk.ConversationMemoryKindUserPreference && candidate.Scope == agentsdk.ConversationMemoryScopeTenant || candidate.Kind == agentsdk.ConversationMemoryKindProjectFact && (candidate.Scope == agentsdk.ConversationMemoryScopeTenant || candidate.Scope == agentsdk.ConversationMemoryScopeProject) || candidate.Kind == agentsdk.ConversationMemoryKindTaskContext && candidate.Scope == agentsdk.ConversationMemoryScopeTask
		if !personalCandidate {
			continue
		}
		scope := agentsdk.ConversationMemoryScope{Kind: candidate.Scope}
		if candidate.Scope == agentsdk.ConversationMemoryScopeProject {
			scope.ProjectID = candidate.ScopeID
		} else if candidate.Scope == agentsdk.ConversationMemoryScopeTask {
			scope.TaskID, scope.ConversationID = candidate.ScopeID, request.Context.ConversationID
		}
		receipt := agentsdk.AgentMemoryCandidateReceipt{CandidateID: candidate.ID}
		var conflict *agentsdk.ConversationMemory
		semanticComparisonExists := false
		for index := range existing {
			memory := &existing[index]
			if memory.Kind != candidate.Kind || !candidateScopeMatches(*memory, candidate) {
				continue
			}
			if (memory.Status == agentsdk.AgentMemoryStatusActive || memory.Status == agentsdk.AgentMemoryStatusCandidate) && strings.EqualFold(strings.TrimSpace(memory.Content), strings.TrimSpace(candidate.Content)) {
				receipt.Disposition, receipt.MemoryID, receipt.Revision = agentsdk.AgentMemoryCandidateDuplicate, memory.ID, strconv.FormatInt(memory.Revision, 10)
				break
			}
			if memory.Status != agentsdk.AgentMemoryStatusActive || !memory.Enabled {
				continue
			}
			semanticComparisonExists = true
			if candidateRelated(*memory, candidate) && (conflict == nil || memory.UpdatedAt.After(conflict.UpdatedAt)) {
				conflict = memory
			}
		}
		if receipt.Disposition != "" {
			receipts = append(receipts, receipt)
			continue
		}
		semanticReviewReason := ""
		if candidate.Kind == agentsdk.ConversationMemoryKindUserPreference && !candidate.RequiresReview && conflict == nil && semanticComparisonExists {
			switch {
			case agentsdk.EffectiveAgentMemoryRetrievalMode(request.Context.Policy, request.Context.Preference) != agentsdk.AgentMemoryRetrievalHybrid:
				semanticReviewReason = "semantic_conflict_check_disabled"
			case provider.ranker == nil:
				semanticReviewReason = "semantic_conflict_check_unavailable"
			case len(request.Candidates) != 1:
				// The public SDK ranker accepts one query only. Never hide N
				// provider calls inside a candidate batch; collections without a
				// true batch semantic port stay disabled and require review.
				semanticReviewReason = "semantic_conflict_check_batch_unavailable"
			default:
				semanticConflict, rankErr := semanticConflict(ctx, provider.ranker, request.Context, existing, candidate)
				if rankErr != nil {
					semanticReviewReason = "semantic_conflict_check_failed"
				} else if semanticConflict != nil {
					conflict, semanticReviewReason = semanticConflict, "possible_semantic_conflict"
				}
			}
		}
		status, enabled := agentsdk.AgentMemoryStatusCandidate, false
		if request.Context.Policy.CandidateMode == agentsdk.AgentMemoryCandidatePersonal && candidate.Confidence >= 0.85 && conflict == nil && semanticReviewReason == "" && !candidate.RequiresReview {
			status, enabled = agentsdk.AgentMemoryStatusActive, true
		}
		memoryID := "mem_auto_" + hashText(request.Context.TenantID + "\x00" + request.Context.UserID + "\x00" + candidate.ID + "\x00" + candidate.Title + "\x00" + candidate.Content)[:32]
		supersedes := ""
		if conflict != nil {
			supersedes = conflict.ID
		}
		capturedAt := candidate.Source.CapturedAt
		if capturedAt.IsZero() {
			capturedAt = plannedAt
		}
		source := &agentsdk.ConversationMemorySource{
			Kind: "automatic_candidate", ProviderKey: candidate.Source.ProviderKey, SourceID: candidate.Source.SourceID,
			SourceRevision: candidate.Source.SourceRevision, URI: candidate.Source.URI, CapturedAt: capturedAt,
		}
		switch request.Context.Consumer {
		case agentsdk.AgentMemoryConsumerConversation:
			source.ConversationID, source.RunID = request.Context.ConversationID, request.Context.RunID
		case agentsdk.AgentMemoryConsumerTask:
			source.TaskID, source.RunID = request.Context.TaskID, request.Context.RunID
		}
		write := agentsdk.ConversationMemoryWrite{
			ID: memoryID, Kind: candidate.Kind, Title: strings.TrimSpace(candidate.Title), Content: strings.TrimSpace(candidate.Content),
			Enabled: enabled, Status: status, Scope: scope, AppliesTo: NormalizeTopics(candidate.AppliesTo),
			Importance: 0.6, Confidence: clamp(candidate.Confidence), SupersedesID: supersedes, Source: source,
		}
		switch {
		case status == agentsdk.AgentMemoryStatusActive:
			receipt.Disposition = agentsdk.AgentMemoryCandidateAutoApproved
		case conflict != nil:
			receipt.Disposition, receipt.Reason = agentsdk.AgentMemoryCandidateReviewRequired, defaultString(semanticReviewReason, "possible_conflict")
		case semanticReviewReason != "":
			receipt.Disposition, receipt.Reason = agentsdk.AgentMemoryCandidateReviewRequired, semanticReviewReason
		default:
			receipt.Disposition = agentsdk.AgentMemoryCandidateReviewRequired
		}
		receipts = append(receipts, receipt)
		pending = append(pending, pendingReceipt{index: len(receipts) - 1, memoryID: memoryID})
		writes = append(writes, write)
		existing = append(existing, agentsdk.ConversationMemory{
			ID: memoryID, Kind: write.Kind, Title: write.Title, Content: write.Content, Enabled: write.Enabled, Status: write.Status,
			Scope: write.Scope, AppliesTo: append([]string(nil), write.AppliesTo...), Source: source, Importance: write.Importance,
			Confidence: write.Confidence, SupersedesID: write.SupersedesID, Revision: 1, CreatedAt: plannedAt, UpdatedAt: plannedAt,
		})
	}
	if len(writes) == 0 {
		return receipts, nil
	}
	written, err := writer.WriteMemoryCandidates(ctx, writes, authority)
	if err != nil {
		return nil, fmt.Errorf("write Personal Memory candidate collection: %w", err)
	}
	if len(written) != len(writes) {
		return nil, fmt.Errorf("Personal Memory candidate batch result count %d does not match request count %d", len(written), len(writes))
	}
	writtenByID := make(map[string]agentsdk.ConversationMemory, len(written))
	for _, memory := range written {
		if memory.ID == "" || memory.Revision < 1 {
			return nil, fmt.Errorf("Personal Memory candidate batch returned an invalid item")
		}
		if _, duplicate := writtenByID[memory.ID]; duplicate {
			return nil, fmt.Errorf("Personal Memory candidate batch returned duplicate item %q", memory.ID)
		}
		writtenByID[memory.ID] = memory
	}
	for _, item := range pending {
		memory, found := writtenByID[item.memoryID]
		if !found {
			return nil, fmt.Errorf("Personal Memory candidate batch omitted item %q", item.memoryID)
		}
		receipts[item.index].MemoryID = memory.ID
		receipts[item.index].Revision = strconv.FormatInt(memory.Revision, 10)
	}
	return receipts, nil
}

func semanticConflict(ctx context.Context, ranker agentsdk.MemoryContextRanker, request agentsdk.MemoryContextRequest, existing []agentsdk.ConversationMemory, candidate agentsdk.AgentMemoryCandidate) (*agentsdk.ConversationMemory, error) {
	items := make([]agentsdk.MemoryContextItem, 0, len(existing))
	positions := map[string]int{}
	for index, value := range existing {
		memory := Normalize(value)
		if memory.Kind != candidate.Kind || memory.Status != agentsdk.AgentMemoryStatusActive || !memory.Enabled || !candidateScopeMatches(memory, candidate) {
			continue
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
		item := agentsdk.MemoryContextItem{
			ID: memory.ID, ProviderKey: agentsdk.AgentMemoryProviderPersonal, Revision: strconv.FormatInt(memory.Revision, 10), Kind: memory.Kind,
			Scope: memory.Scope.Kind, ScopeID: scopeID, Title: memory.Title, Content: memory.Content, AppliesTo: append([]string(nil), memory.AppliesTo...),
			Status: memory.Status, Importance: memory.Importance, Confidence: memory.Confidence, UpdatedAt: memory.UpdatedAt,
			Source: agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderPersonal, SourceID: memory.ID, SourceRevision: strconv.FormatInt(memory.Revision, 10)},
		}
		positions[rankKey(item.ProviderKey, item.ID, item.Revision)] = index
		items = append(items, item)
		if len(items) == agentsdk.AgentMemoryMaxRankItems {
			break
		}
	}
	if len(items) == 0 {
		return nil, nil
	}
	rankCtx, cancel, ready := boundedRankContext(ctx)
	if !ready {
		return nil, fmt.Errorf("Memory semantic conflict check deadline is too short")
	}
	defer cancel()
	contextRequest := request
	contextRequest.Query = strings.TrimSpace(candidate.Title + "\n" + candidate.Content + "\n" + strings.Join(candidate.AppliesTo, "\n"))
	ranked, err := ranker.RankMemoryContext(rankCtx, agentsdk.MemoryContextRankRequest{Context: contextRequest, Items: items})
	if err != nil {
		return nil, err
	}
	bestIndex, bestScore := -1, 0.0
	seen := map[string]struct{}{}
	for _, score := range ranked.Scores {
		key := rankKey(strings.TrimSpace(score.ProviderKey), strings.TrimSpace(score.MemoryID), strings.TrimSpace(score.Revision))
		index, found := positions[key]
		_, duplicate := seen[key]
		if !found || duplicate || !unit(score.Relevance) {
			return nil, fmt.Errorf("Memory semantic conflict score is invalid")
		}
		seen[key] = struct{}{}
		if score.Relevance > bestScore {
			bestIndex, bestScore = index, score.Relevance
		}
	}
	if bestIndex < 0 || bestScore < 0.78 {
		return nil, nil
	}
	return &existing[bestIndex], nil
}

func candidateScopeMatches(memory agentsdk.ConversationMemory, candidate agentsdk.AgentMemoryCandidate) bool {
	if memory.Scope.Kind != candidate.Scope {
		return false
	}
	switch candidate.Scope {
	case agentsdk.ConversationMemoryScopeTenant:
		return candidate.ScopeID == ""
	case agentsdk.ConversationMemoryScopeProject:
		return candidate.ScopeID != "" && memory.Scope.ProjectID == candidate.ScopeID
	case agentsdk.ConversationMemoryScopeConversation:
		return candidate.ScopeID != "" && memory.Scope.ConversationID == candidate.ScopeID
	case agentsdk.ConversationMemoryScopeTask:
		return candidate.ScopeID != "" && memory.Scope.TaskID == candidate.ScopeID
	default:
		return false
	}
}

func candidateRelated(memory agentsdk.ConversationMemory, candidate agentsdk.AgentMemoryCandidate) bool {
	if strings.EqualFold(strings.TrimSpace(memory.Title), strings.TrimSpace(candidate.Title)) {
		return true
	}
	topics := map[string]struct{}{}
	for _, topic := range memory.AppliesTo {
		topics[strings.ToLower(strings.TrimSpace(topic))] = struct{}{}
	}
	for _, topic := range candidate.AppliesTo {
		if _, found := topics[strings.ToLower(strings.TrimSpace(topic))]; found {
			return true
		}
	}
	item := agentsdk.MemoryContextItem{Title: memory.Title, Content: memory.Content, AppliesTo: memory.AppliesTo}
	return lexicalRelevance(item, candidate.Title+"\n"+strings.Join(candidate.AppliesTo, "\n")) >= 0.7
}

func boundedRankContext(parent context.Context) (context.Context, context.CancelFunc, bool) {
	timeout := 5 * time.Second
	if deadline, ok := parent.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 2*time.Second {
			return nil, func() {}, false
		}
		timeout = min(timeout, remaining-time.Second)
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	return ctx, cancel, true
}

func rankKey(providerKey, memoryID, revision string) string {
	return providerKey + "\x00" + memoryID + "\x00" + revision
}

func unit(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 1
}

func lexicalRelevance(item agentsdk.MemoryContextItem, query string) float64 {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return 0
	}
	haystack := strings.ToLower(item.Title + "\n" + item.Content + "\n" + strings.Join(item.AppliesTo, "\n"))
	for _, topic := range item.AppliesTo {
		topic = strings.ToLower(strings.TrimSpace(topic))
		if topic != "" && (strings.Contains(query, topic) || strings.Contains(topic, query)) {
			return 1
		}
	}
	if title := strings.ToLower(strings.TrimSpace(item.Title)); title != "" && (strings.Contains(query, title) || strings.Contains(title, query)) {
		return 0.9
	}
	words := memoryTerms(query)
	matched := 0
	for _, word := range words {
		if len([]rune(word)) >= 2 && strings.Contains(haystack, word) {
			matched++
		}
	}
	if matched > 0 {
		return min(0.8, float64(matched)/float64(max(2, len(words)))+0.2)
	}
	runes := []rune(query)
	for index := 0; index+3 <= len(runes); index++ {
		fragment := string(runes[index : index+3])
		if strings.IndexFunc(fragment, unicode.IsLetter) >= 0 && strings.Contains(haystack, fragment) {
			return 0.25
		}
	}
	return 0
}

func clamp(value float64) float64 { return min(1, max(0, value)) }

func defaultString(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}
