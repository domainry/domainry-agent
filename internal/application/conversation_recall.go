package application

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-foundation/logging"
)

const (
	conversationRecallMaxCandidates = 64
	conversationRecallMaxItems      = 6
	conversationRecallMaxBytes      = 4096
	conversationRecallReserveBytes  = 2048
	conversationRecallExcerptBytes  = 768
	conversationRecallSearchPages   = 3
)

const conversationRecallProvider = "conversation_recall"

type conversationRecallCandidate struct {
	hit      agentsdk.ConversationHistoryHit
	score    float64
	literal  bool
	complete bool
}

// The active question is most useful for exact lookup. A small amount of
// unsummarized context is included for semantic ranking so references such as
// "that option" can be resolved without copying the whole active window into
// the retrieval request.
func conversationRecallCurrentRequest(history []agentsdk.ConversationMessage) (string, int) {
	for index := len(history) - 1; index >= 0; index-- {
		if history[index].Role == "user" && strings.TrimSpace(history[index].Content) != "" {
			return strings.TrimSpace(history[index].Content), index
		}
	}
	return "", -1
}

func conversationRecallQuery(history []agentsdk.ConversationMessage) string {
	current, currentIndex := conversationRecallCurrentRequest(history)
	if current == "" {
		return ""
	}
	var out strings.Builder
	out.WriteString("Current user request:\n")
	out.WriteString(truncateUTF8(current, 2048))
	start := max(0, currentIndex-4)
	if start < currentIndex {
		out.WriteString("\n\nRecent unsummarized context:\n")
		for _, message := range history[start:currentIndex] {
			if message.Role != "user" && message.Role != "assistant" || strings.TrimSpace(message.Content) == "" {
				continue
			}
			out.WriteString("[")
			out.WriteString(strconv.FormatInt(message.Seq, 10))
			out.WriteByte(' ')
			out.WriteString(message.Role)
			out.WriteString("] ")
			out.WriteString(truncateUTF8(strings.TrimSpace(message.Content), 384))
			out.WriteByte('\n')
		}
	}
	return truncateUTF8(strings.TrimSpace(out.String()), 4096)
}

func weakConversationRecallTerm(value string) bool {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return true
	}
	weak := map[string]bool{
		"a": true, "an": true, "and": true, "are": true, "before": true, "current": true, "did": true, "do": true,
		"earlier": true, "history": true, "how": true, "i": true, "in": true, "is": true, "it": true, "now": true,
		"of": true, "on": true, "or": true, "our": true, "previous": true, "that": true, "the": true, "this": true,
		"to": true, "was": true, "we": true, "what": true, "when": true, "where": true, "which": true, "who": true,
		"you": true, "之前": true, "以前": true, "刚才": true, "前面": true, "当前": true, "现在": true, "这个": true,
		"那个": true, "它": true, "什么": true, "哪个": true, "是谁": true, "多少": true, "如何": true,
	}
	if weak[value] {
		return true
	}
	unique := map[rune]bool{}
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			unique[r] = true
		}
	}
	return len([]rune(value)) >= 12 && len(unique) <= 2
}

func conversationRecallSearchQueries(history []agentsdk.ConversationMessage) []string {
	inputs := []string{}
	for index := len(history) - 1; index >= 0 && len(inputs) < 3; index-- {
		message := history[index]
		if message.Role != "user" && message.Role != "assistant" || strings.TrimSpace(message.Content) == "" {
			continue
		}
		inputs = append(inputs, message.Content)
	}
	queries := []string{}
	seen := map[string]bool{}
	for _, input := range inputs {
		for _, query := range memoryHistoryQueries(input) {
			key := strings.ToLower(strings.TrimSpace(query))
			if weakConversationRecallTerm(key) || seen[key] {
				continue
			}
			seen[key] = true
			queries = append(queries, strings.TrimSpace(query))
			if len(queries) == 4 {
				return queries
			}
		}
	}
	return queries
}

func conversationRecallIntent(query string) bool {
	lower := strings.ToLower(query)
	for _, marker := range []string{
		"previous", "earlier", "before", "last time", "you said", "we said", "discussed", "decided", "remember", "recall", "history",
		"pending", "remaining", "unfinished", "task", "todo", "continue", "follow up", "what ", "which ", "who ", "when ", "where ", "how ",
		"之前", "以前", "刚才", "前面", "上次", "你说", "我们说", "讨论", "决定", "记得", "回忆", "历史", "待办", "任务",
		"未完成", "剩余", "还有", "继续", "哪个", "什么", "是谁", "多少", "何时", "哪里", "这个", "那个", "它",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func addConversationRecallCandidate(candidates map[string]*conversationRecallCandidate, hit agentsdk.ConversationHistoryHit, score float64, literal, complete bool) {
	if (hit.Role != "user" && hit.Role != "assistant") || strings.TrimSpace(hit.Excerpt) == "" || hit.MessageID == "" {
		return
	}
	if existing := candidates[hit.MessageID]; existing != nil {
		if literal && !existing.literal {
			existing.hit.Excerpt = hit.Excerpt
			existing.literal = true
			existing.complete = complete
		}
		existing.score = max(existing.score, score)
		return
	}
	if len(candidates) >= conversationRecallMaxCandidates {
		return
	}
	candidates[hit.MessageID] = &conversationRecallCandidate{hit: hit, score: score, literal: literal, complete: complete}
}

func (s *conversationContextUseCases) searchConversationRecall(ctx context.Context, claim agentpersistence.ConversationClaim, summary agentsdk.ConversationSummary, history []agentsdk.ConversationMessage, candidates map[string]*conversationRecallCandidate) {
	repository := s.repositoryCapabilities().core.history
	if repository == nil {
		return
	}
	for _, query := range conversationRecallSearchQueries(history) {
		cursor := ""
		seenCursors := map[string]bool{}
		for pageNumber := 0; pageNumber < conversationRecallSearchPages; pageNumber++ {
			page, err := repository.SearchHistory(ctx, agentsdk.ConversationHistorySearch{Query: query, ConversationID: claim.Run.ConversationID, Cursor: cursor, Limit: 20}, claim.Authority)
			if err != nil {
				logging.RecordFailure(ctx, "agent_conversation_recall_search_failed", err, logging.Failure{Stage: "conversation_recall", Dependency: "conversation_history"})
				break
			}
			for _, hit := range page.Items {
				if hit.ConversationID == claim.Run.ConversationID && hit.Seq > 0 && hit.Seq <= summary.ThroughSeq {
					addConversationRecallCandidate(candidates, hit, historyQueryRelevance(query), true, false)
				}
			}
			if len(candidates) >= conversationRecallMaxCandidates || page.Complete || page.NextCursor == "" || seenCursors[page.NextCursor] {
				break
			}
			seenCursors[page.NextCursor] = true
			cursor = page.NextCursor
		}
	}
}

func (s *conversationContextUseCases) sampleConversationRecall(ctx context.Context, claim agentpersistence.ConversationClaim, summary agentsdk.ConversationSummary, candidates map[string]*conversationRecallCandidate) {
	appendMessages := func(messages []agentsdk.ConversationMessage) {
		for _, message := range messages {
			content := strings.TrimSpace(message.Content)
			if message.Seq <= 0 || message.Seq > summary.ThroughSeq || content == "" {
				continue
			}
			excerpt := truncateUTF8(content, 1024)
			addConversationRecallCandidate(candidates, agentsdk.ConversationHistoryHit{
				ConversationID: message.ConversationID, MessageID: message.ID, RunID: message.RunID, Seq: message.Seq,
				Role: message.Role, Excerpt: excerpt, CreatedAt: message.CreatedAt,
			}, 0, false, len(excerpt) == len(content))
		}
	}
	head, err := s.repo.History(ctx, claim.Run.ConversationID, 0, summary.ThroughSeq, 12, claim.Authority)
	if err != nil {
		logging.RecordFailure(ctx, "agent_conversation_recall_sample_failed", err, logging.Failure{Stage: "conversation_recall", Dependency: "conversation_history"})
		return
	}
	appendMessages(head)
	tailAfter := max(int64(0), summary.ThroughSeq-48)
	tail, err := s.repo.History(ctx, claim.Run.ConversationID, tailAfter, summary.ThroughSeq, 48, claim.Authority)
	if err != nil {
		logging.RecordFailure(ctx, "agent_conversation_recall_sample_failed", err, logging.Failure{Stage: "conversation_recall", Dependency: "conversation_history"})
		return
	}
	appendMessages(tail)
}

func (s *conversationContextUseCases) rankConversationRecall(ctx context.Context, claim agentpersistence.ConversationClaim, query string, candidates map[string]*conversationRecallCandidate) {
	if s.options.MemoryRanker == nil || len(candidates) == 0 {
		return
	}
	ordered := make([]*conversationRecallCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		ordered = append(ordered, candidate)
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].literal != ordered[j].literal {
			return ordered[i].literal
		}
		return ordered[i].hit.Seq > ordered[j].hit.Seq
	})
	items := make([]agentsdk.MemoryContextItem, 0, len(ordered))
	positions := map[string]*conversationRecallCandidate{}
	used := 0
	for _, candidate := range ordered {
		item := agentsdk.MemoryContextItem{
			ID: candidate.hit.MessageID, ProviderKey: conversationRecallProvider, Revision: strconv.FormatInt(candidate.hit.Seq, 10),
			Kind: "conversation_history", Scope: agentsdk.ConversationMemoryScopeConversation, ScopeID: claim.Run.ConversationID,
			Title: "Compacted " + candidate.hit.Role + " message", Content: truncateUTF8(candidate.hit.Excerpt, 1024), UpdatedAt: candidate.hit.CreatedAt,
			Source: agentsdk.AgentMemorySource{ProviderKey: conversationRecallProvider, SourceID: candidate.hit.MessageID, SourceRevision: strconv.FormatInt(candidate.hit.Seq, 10), Kind: "conversation_message", URI: "conversation://" + claim.Run.ConversationID + "/messages/" + candidate.hit.MessageID, CapturedAt: candidate.hit.CreatedAt},
		}
		raw, marshalErr := json.Marshal(item)
		if marshalErr != nil {
			logging.RecordFailure(ctx, "agent_conversation_recall_item_encode_failed", fmt.Errorf("encode conversation recall item: %w", marshalErr), logging.Failure{Stage: "conversation_recall", Dependency: "memory_ranker"})
			return
		}
		if len(items) == agentsdk.AgentMemoryMaxRankItems || used+len(raw) > agentsdk.AgentMemoryMaxRankBytes {
			continue
		}
		used += len(raw)
		items = append(items, item)
		positions[memoryRankKey(item.ProviderKey, item.ID, item.Revision)] = candidate
	}
	if len(items) == 0 {
		return
	}
	rankCtx, cancel, ready := boundedMemoryRankContext(ctx)
	if !ready {
		return
	}
	defer cancel()
	request := agentsdk.MemoryContextRequest{
		Consumer: agentsdk.AgentMemoryConsumerConversation, RuntimeID: claim.Authority.RuntimeID, TenantID: claim.Authority.TenantID,
		UserID: claim.Authority.UserID, RoleKey: claim.Authority.RoleKey, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Query: query,
		Policy: agentsdk.AgentMemoryPolicy{Enabled: true, ReferenceHistory: true, RetrievalMode: agentsdk.AgentMemoryRetrievalHybrid},
	}
	ranked, err := s.options.MemoryRanker.RankMemoryContext(rankCtx, agentsdk.MemoryContextRankRequest{Context: request, Items: items})
	if err != nil {
		logging.RecordFailure(ctx, "agent_conversation_recall_rank_failed", err, logging.Failure{Stage: "conversation_recall", Dependency: "memory_ranker"})
		return
	}
	if len(ranked.Scores) != len(items) {
		logging.RecordFailure(ctx, "agent_conversation_recall_rank_invalid", fmt.Errorf("memory ranker returned %d scores for %d messages", len(ranked.Scores), len(items)), logging.Failure{Stage: "conversation_recall", Dependency: "memory_ranker"})
		return
	}
	seen := map[string]bool{}
	relevance := map[string]float64{}
	for _, score := range ranked.Scores {
		key := memoryRankKey(strings.TrimSpace(score.ProviderKey), strings.TrimSpace(score.MemoryID), strings.TrimSpace(score.Revision))
		candidate := positions[key]
		if candidate == nil || seen[key] || !finiteUnit(score.Relevance) {
			logging.RecordFailure(ctx, "agent_conversation_recall_rank_invalid", fmt.Errorf("memory ranker returned an invalid conversation recall score"), logging.Failure{Stage: "conversation_recall", Dependency: "memory_ranker"})
			return
		}
		seen[key] = true
		relevance[key] = score.Relevance
	}
	for key, score := range relevance {
		candidate := positions[key]
		// A valid semantic pass may lower a coincidental substring match. If the
		// ranker fails or times out this loop is never reached, preserving literal
		// scores as the deterministic fallback.
		candidate.score = score
	}
}

func conversationRecallMessage(claim agentpersistence.ConversationClaim, summary agentsdk.ConversationSummary, query string, candidates map[string]*conversationRecallCandidate, maxBytes int) (agentsdk.ConversationModelMessage, error) {
	maxBytes = min(maxBytes, conversationRecallMaxBytes)
	if maxBytes < 512 {
		return agentsdk.ConversationModelMessage{}, nil
	}
	selected := make([]*conversationRecallCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.score >= 0.5 {
			selected = append(selected, candidate)
		}
	}
	sort.SliceStable(selected, func(i, j int) bool {
		if selected[i].score != selected[j].score {
			return selected[i].score > selected[j].score
		}
		return selected[i].hit.Seq > selected[j].hit.Seq
	})
	if len(selected) > conversationRecallMaxItems {
		selected = selected[:conversationRecallMaxItems]
	}
	sort.SliceStable(selected, func(i, j int) bool { return selected[i].hit.Seq < selected[j].hit.Seq })
	type recalledMessage struct {
		MessageID string `json:"message_id"`
		RunID     string `json:"run_id,omitempty"`
		Seq       int64  `json:"seq"`
		Role      string `json:"role"`
		Excerpt   string `json:"content_excerpt"`
		Complete  bool   `json:"complete"`
	}
	payload := struct {
		ContextType          string            `json:"context_type"`
		ConversationID       string            `json:"conversation_id"`
		SummaryID            string            `json:"summary_id"`
		SummarizedThroughSeq int64             `json:"summarized_through_seq"`
		QueryHash            string            `json:"query_hash"`
		Items                []recalledMessage `json:"items"`
	}{ContextType: "conversation_recall", ConversationID: summary.ConversationID, SummaryID: summary.ID, SummarizedThroughSeq: summary.ThroughSeq, QueryHash: hashText(query)[:32], Items: []recalledMessage{}}
	messageForPayload := func() (agentsdk.ConversationModelMessage, error) {
		return conversationContextObjectMessage(conversationContextObjectSpec{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID,
			IDPrefix: "recall", Kind: agentharness.ContextKindDerived, Trust: agentharness.ContextTrustUntrustedData,
			OriginClass: agentharness.ContextOriginDerivedData,
			Locator:     "conversation-recall:" + summary.ID + ":" + payload.QueryHash,
			Revision:    summary.ID + "-" + payload.QueryHash,
			Payload:     payload,
		})
	}
	for _, candidate := range selected {
		excerptBytes := min(conversationRecallExcerptBytes, len(candidate.hit.Excerpt))
		for excerptBytes >= 64 {
			item := recalledMessage{
				MessageID: candidate.hit.MessageID, RunID: candidate.hit.RunID, Seq: candidate.hit.Seq, Role: candidate.hit.Role,
				Excerpt: truncateUTF8(strings.TrimSpace(candidate.hit.Excerpt), excerptBytes), Complete: candidate.complete && excerptBytes >= len(candidate.hit.Excerpt),
			}
			payload.Items = append(payload.Items, item)
			message, err := messageForPayload()
			if err != nil {
				return agentsdk.ConversationModelMessage{}, err
			}
			size := len(message.Content)
			if size <= maxBytes {
				break
			}
			payload.Items = payload.Items[:len(payload.Items)-1]
			excerptBytes -= size - maxBytes + 16
		}
	}
	if len(payload.Items) == 0 {
		return agentsdk.ConversationModelMessage{}, nil
	}
	message, err := messageForPayload()
	if err != nil {
		return agentsdk.ConversationModelMessage{}, err
	}
	if len(message.Content) > maxBytes {
		return agentsdk.ConversationModelMessage{}, nil
	}
	return message, nil
}

func (s *conversationContextUseCases) conversationRecallContext(ctx context.Context, claim agentpersistence.ConversationClaim, summary agentsdk.ConversationSummary, history []agentsdk.ConversationMessage, maxBytes int) (agentsdk.ConversationModelMessage, error) {
	if summary.ID == "" || summary.ThroughSeq < 1 {
		return agentsdk.ConversationModelMessage{}, nil
	}
	current, _ := conversationRecallCurrentRequest(history)
	if !conversationRecallIntent(current) {
		return agentsdk.ConversationModelMessage{}, nil
	}
	query := conversationRecallQuery(history)
	if query == "" {
		return agentsdk.ConversationModelMessage{}, nil
	}
	candidates := map[string]*conversationRecallCandidate{}
	s.searchConversationRecall(ctx, claim, summary, history, candidates)
	if s.options.MemoryRanker != nil {
		s.sampleConversationRecall(ctx, claim, summary, candidates)
		s.rankConversationRecall(ctx, claim, query, candidates)
	}
	return conversationRecallMessage(claim, summary, query, candidates, maxBytes)
}
