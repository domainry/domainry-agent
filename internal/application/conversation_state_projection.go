package application

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

const (
	conversationStateFact      = "fact"
	conversationStateEntity    = "entity"
	conversationStateOwnership = "ownership"
	conversationStateDecision  = "decision"
	conversationStateCandidate = "candidate_selection"
	conversationStateRule      = "rule"
	conversationStateTask      = "task"
)

var conversationStateKindOrder = []string{
	conversationStateFact,
	conversationStateEntity,
	conversationStateOwnership,
	conversationStateDecision,
	conversationStateCandidate,
	conversationStateRule,
	conversationStateTask,
}

var conversationStateKinds = map[string]bool{
	conversationStateFact: true, conversationStateEntity: true,
	conversationStateOwnership: true, conversationStateDecision: true,
	conversationStateCandidate: true, conversationStateRule: true,
	conversationStateTask: true,
}

var conversationStateKindCodes = map[string]string{
	conversationStateFact: "f", conversationStateEntity: "e",
	conversationStateOwnership: "o", conversationStateDecision: "d",
	conversationStateCandidate: "c", conversationStateRule: "r",
	conversationStateTask: "t",
}

// Retention weights express the general value of each current-state class when
// the hard summary envelope cannot hold every complete relation. Exact facts,
// rules and live work receive more room than descriptive profiles; no class is
// allowed to disappear merely because another class has shorter records.
var conversationStateRetentionWeights = map[string]int{
	conversationStateFact:      20,
	conversationStateEntity:    10,
	conversationStateOwnership: 10,
	conversationStateDecision:  15,
	conversationStateCandidate: 10,
	conversationStateRule:      20,
	conversationStateTask:      15,
}

// conversationStateRecord is the compact persisted form of one complete
// current relation. Key is a host-owned digest of kind, subject and relation;
// the self-contained value carries the readable relation without duplicating
// those identity fields in the byte-bounded summary. ID is derived from the
// stable key and newest supporting source, so it is not persisted separately.
// Source sequence numbers resolve through the stored-history locator;
// supersedes links point to the previous record version.
type conversationStateRecord struct {
	ID           string  `json:"i"`
	Key          string  `json:"key"`
	Kind         string  `json:"k"`
	Value        string  `json:"v"`
	SourceSeqs   []int64 `json:"src"`
	SupersedesID string  `json:"sup,omitempty"`
}

type conversationStateUpdate struct {
	Operation  string  `json:"op"`
	Kind       string  `json:"kind"`
	Subject    string  `json:"subject"`
	Relation   string  `json:"relation"`
	Value      string  `json:"value,omitempty"`
	SourceSeqs []int64 `json:"source_seqs"`
	TargetID   string  `json:"target_id,omitempty"`
	ReplacesID string  `json:"replaces_id,omitempty"`
}

type conversationSummaryDraft struct {
	Handoff   string                    `json:"handoff"`
	RetainIDs []string                  `json:"retain_ids"`
	Updates   []conversationStateUpdate `json:"updates"`
}

func conversationStateKindRank(kind string) int {
	for index, candidate := range conversationStateKindOrder {
		if kind == candidate {
			return index
		}
	}
	return len(conversationStateKindOrder)
}

func conversationStateKey(kind, subject, relation string) string {
	normalize := func(value string) string {
		return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(value)), " "))
	}
	// Length prefixes make the key unambiguous without routing an infallible
	// string tuple through a fallible JSON encoder.
	parts := []string{kind, normalize(subject), normalize(relation)}
	var raw strings.Builder
	for _, part := range parts {
		raw.WriteString(strconv.Itoa(len(part)))
		raw.WriteByte(':')
		raw.WriteString(part)
	}
	digest := sha256.Sum256([]byte(raw.String()))
	return "key_" + base64.RawURLEncoding.EncodeToString(digest[:6])
}

func conversationStateVersionID(key string, sources []int64) string {
	return strings.TrimPrefix(key, "key_") + ":" + strconv.FormatInt(sources[len(sources)-1], 10)
}

func conversationStateKindFromCode(code string) string {
	for kind, candidate := range conversationStateKindCodes {
		if candidate == code {
			return kind
		}
	}
	return ""
}

func validateConversationStateRecord(record conversationStateRecord) error {
	keyBytes, keyErr := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(record.Key, "key_"))
	if !conversationKey(record.ID) || !conversationKey(record.Key) || !strings.HasPrefix(record.Key, "key_") || keyErr != nil || len(keyBytes) != 6 || !conversationStateKinds[record.Kind] || !conversationText(record.Value, 384, true) || len(record.SourceSeqs) == 0 || len(record.SourceSeqs) > 16 {
		return fmt.Errorf("invalid conversation state record")
	}
	if record.SupersedesID != "" && (!conversationKey(record.SupersedesID) || record.SupersedesID == record.ID) {
		return fmt.Errorf("invalid conversation state supersedes link")
	}
	last := int64(0)
	for index, seq := range record.SourceSeqs {
		if seq < 1 || index > 0 && seq <= last {
			return fmt.Errorf("invalid conversation state sources")
		}
		last = seq
	}
	if record.ID != conversationStateVersionID(record.Key, record.SourceSeqs) {
		return fmt.Errorf("invalid conversation state version")
	}
	return nil
}

func conversationStateEscape(value string) string {
	value = strings.ReplaceAll(value, "%", "%25")
	value = strings.ReplaceAll(value, "|", "%7C")
	value = strings.ReplaceAll(value, "\n", "%0A")
	value = strings.ReplaceAll(value, "\r", "%0D")
	return strings.ReplaceAll(value, "\t", "%09")
}

func conversationStateUnescape(value string) (string, error) {
	return url.PathUnescape(value)
}

func encodeConversationStateRecord(record conversationStateRecord) (string, error) {
	if err := validateConversationStateRecord(record); err != nil {
		return "", err
	}
	return strings.Join([]string{
		conversationStateKindCodes[record.Kind],
		conversationStateEscape(record.Key),
		conversationStateEscape(record.Value),
		conversationStateSourceText(record.SourceSeqs),
		conversationStateEscape(record.SupersedesID),
	}, "|"), nil
}

func conversationStateRecordField(kind string) string {
	switch kind {
	case conversationStateRule:
		return "constraints"
	case conversationStateDecision, conversationStateCandidate:
		return "decisions"
	case conversationStateTask:
		return "open_items"
	default:
		return "facts"
	}
}

func encodeConversationSummaryContent(handoff string, records []conversationStateRecord) (agentsdk.ConversationSummaryContent, error) {
	if !conversationText(handoff, 4096, true) {
		return agentsdk.ConversationSummaryContent{}, fmt.Errorf("invalid conversation handoff")
	}
	records = append([]conversationStateRecord(nil), records...)
	sort.Slice(records, func(i, j int) bool {
		left, right := records[i], records[j]
		if conversationStateKindRank(left.Kind) != conversationStateKindRank(right.Kind) {
			return conversationStateKindRank(left.Kind) < conversationStateKindRank(right.Kind)
		}
		return left.Key < right.Key
	})
	content := agentsdk.ConversationSummaryContent{Goal: strings.TrimSpace(handoff)}
	seenKeys, seenIDs := map[string]bool{}, map[string]bool{}
	for _, record := range records {
		key := record.Key
		if seenKeys[key] || seenIDs[record.ID] {
			return agentsdk.ConversationSummaryContent{}, fmt.Errorf("duplicate conversation state record")
		}
		seenKeys[key], seenIDs[record.ID] = true, true
		encoded, err := encodeConversationStateRecord(record)
		if err != nil {
			return agentsdk.ConversationSummaryContent{}, err
		}
		switch conversationStateRecordField(record.Kind) {
		case "constraints":
			content.Constraints = append(content.Constraints, encoded)
		case "decisions":
			content.Decisions = append(content.Decisions, encoded)
		case "open_items":
			content.OpenItems = append(content.OpenItems, encoded)
		default:
			content.Facts = append(content.Facts, encoded)
		}
	}
	return content, nil
}

func decodeConversationStateRecords(content agentsdk.ConversationSummaryContent) ([]conversationStateRecord, error) {
	groups := []struct {
		field  string
		values []string
	}{
		{"constraints", content.Constraints},
		{"facts", content.Facts},
		{"decisions", content.Decisions},
		{"open_items", content.OpenItems},
	}
	records := make([]conversationStateRecord, 0, len(content.Constraints)+len(content.Facts)+len(content.Decisions)+len(content.OpenItems))
	seenKeys, seenIDs := map[string]bool{}, map[string]bool{}
	for _, group := range groups {
		for _, encoded := range group.values {
			parts := strings.Split(encoded, "|")
			if len(parts) != 5 {
				return nil, fmt.Errorf("decode conversation state record")
			}
			values := make([]string, 3)
			for index := range values {
				decoded, decodeErr := conversationStateUnescape(parts[index])
				if decodeErr != nil {
					return nil, fmt.Errorf("decode conversation state record: %w", decodeErr)
				}
				values[index] = decoded
			}
			supersedes, decodeErr := conversationStateUnescape(parts[4])
			if decodeErr != nil {
				return nil, fmt.Errorf("decode conversation state record: %w", decodeErr)
			}
			sourceParts := strings.Split(parts[3], ",")
			sources := make([]int64, len(sourceParts))
			for index, source := range sourceParts {
				sources[index], decodeErr = strconv.ParseInt(source, 10, 64)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode conversation state source: %w", decodeErr)
				}
			}
			kind := conversationStateKindFromCode(values[0])
			record := conversationStateRecord{Key: values[1], Kind: kind, Value: values[2], SourceSeqs: sources, SupersedesID: supersedes}
			record.ID = conversationStateVersionID(record.Key, record.SourceSeqs)
			if conversationStateRecordField(record.Kind) != group.field {
				return nil, fmt.Errorf("conversation state record field mismatch")
			}
			if err := validateConversationStateRecord(record); err != nil {
				return nil, err
			}
			key := record.Key
			if seenKeys[key] || seenIDs[record.ID] {
				return nil, fmt.Errorf("duplicate conversation state record")
			}
			seenKeys[key], seenIDs[record.ID] = true, true
			records = append(records, record)
		}
	}
	return records, nil
}

func conversationStateModelProjection(records []conversationStateRecord) []map[string]any {
	out := make([]map[string]any, 0, len(records))
	for _, record := range records {
		item := map[string]any{
			"id": record.ID, "kind": record.Kind, "value": record.Value,
			"source_seqs": record.SourceSeqs,
		}
		if record.SupersedesID != "" {
			item["supersedes_id"] = record.SupersedesID
		}
		out = append(out, item)
	}
	return out
}

func conversationAuxiliaryStateRecords(records []conversationStateRecord) []conversationStateRecord {
	out := make([]conversationStateRecord, 0, len(records))
	for _, record := range records {
		if record.Kind == conversationStateRule || record.Kind == conversationStateTask {
			out = append(out, record)
		}
	}
	return out
}

func decodeConversationSummaryDraft(raw string, maxBytes int) (conversationSummaryDraft, error) {
	var draft conversationSummaryDraft
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "```") {
		first, last := strings.IndexByte(text, '\n'), strings.LastIndexByte(text, '\n')
		if first < 0 || last <= first || strings.TrimSpace(text[last+1:]) != "```" {
			return draft, fmt.Errorf("invalid summary fence")
		}
		header := strings.TrimSpace(text[:first])
		if header != "```json" && header != "```" {
			return draft, fmt.Errorf("invalid summary fence")
		}
		text = strings.TrimSpace(text[first+1 : last])
	}
	if !conversationText(text, maxBytes, true) {
		return draft, fmt.Errorf("invalid summary draft size")
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&draft); err != nil {
		return draft, fmt.Errorf("decode summary draft: %w", err)
	}
	if decoder.Decode(&struct{}{}) == nil || !conversationText(draft.Handoff, 4096, true) || draft.RetainIDs == nil || len(draft.RetainIDs) > 256 || len(draft.Updates) > 256 {
		return conversationSummaryDraft{}, fmt.Errorf("invalid summary draft")
	}
	return draft, nil
}

func applyConversationStateUpdates(previous []conversationStateRecord, retainIDs []string, updates []conversationStateUpdate, sources []agentsdk.ConversationMessage) ([]conversationStateRecord, error) {
	byKey, byID := map[string]conversationStateRecord{}, map[string]conversationStateRecord{}
	for _, record := range previous {
		byKey[record.Key] = record
		byID[record.ID] = record
	}
	nextByKey, nextByID := map[string]conversationStateRecord{}, map[string]conversationStateRecord{}
	covered := map[string]bool{}
	for _, id := range retainIDs {
		id = strings.TrimSpace(id)
		record, exists := byID[id]
		if !exists || covered[id] {
			return nil, fmt.Errorf("conversation state retain id is not current")
		}
		covered[id] = true
		nextByKey[record.Key], nextByID[record.ID] = record, record
	}
	allowedSources := map[int64]bool{}
	for _, source := range sources {
		allowedSources[source.Seq] = true
	}
	changed := map[string]bool{}
	for _, update := range updates {
		update.Operation = strings.TrimSpace(update.Operation)
		update.Kind = strings.TrimSpace(update.Kind)
		update.Subject = strings.TrimSpace(update.Subject)
		update.Relation = strings.TrimSpace(update.Relation)
		update.Value = strings.TrimSpace(update.Value)
		update.TargetID = strings.TrimSpace(update.TargetID)
		update.ReplacesID = strings.TrimSpace(update.ReplacesID)
		if (update.Operation != "upsert" && update.Operation != "remove") || !conversationStateKinds[update.Kind] || !conversationText(update.Subject, 160, true) || !conversationText(update.Relation, 96, true) || len(update.SourceSeqs) == 0 || len(update.SourceSeqs) > 16 || update.TargetID != "" && update.ReplacesID != "" {
			return nil, fmt.Errorf("invalid conversation state update")
		}
		sort.Slice(update.SourceSeqs, func(i, j int) bool { return update.SourceSeqs[i] < update.SourceSeqs[j] })
		for index, seq := range update.SourceSeqs {
			if !allowedSources[seq] || index > 0 && seq == update.SourceSeqs[index-1] {
				return nil, fmt.Errorf("conversation state update cites unavailable source")
			}
		}
		key := conversationStateKey(update.Kind, update.Subject, update.Relation)
		previousRecord, exists := byKey[key]
		if update.TargetID != "" {
			targeted, found := byID[update.TargetID]
			if !found || exists && targeted.ID != previousRecord.ID || targeted.Kind != update.Kind {
				return nil, fmt.Errorf("conversation state target is not current")
			}
			previousRecord, exists, key = targeted, true, targeted.Key
		} else if update.ReplacesID != "" {
			replaced, found := byID[update.ReplacesID]
			if !found || exists && replaced.ID != previousRecord.ID {
				return nil, fmt.Errorf("conversation state replacement is not current")
			}
			previousRecord, exists = replaced, true
		}
		if changed[key] {
			return nil, fmt.Errorf("duplicate conversation state update")
		}
		changed[key] = true
		if exists {
			if covered[previousRecord.ID] {
				return nil, fmt.Errorf("conversation state record was both retained and updated")
			}
			covered[previousRecord.ID] = true
		}
		if update.Operation == "remove" {
			if !exists || update.Value != "" {
				return nil, fmt.Errorf("conversation state removal is not current")
			}
			continue
		}
		if !conversationText(update.Value, 384, true) {
			return nil, fmt.Errorf("invalid conversation state value")
		}
		if exists && previousRecord.Value == update.Value && previousRecord.Kind == update.Kind {
			nextByKey[previousRecord.Key], nextByID[previousRecord.ID] = previousRecord, previousRecord
			continue
		}
		supersedes := ""
		if exists {
			supersedes = previousRecord.ID
		}
		id := conversationStateVersionID(key, update.SourceSeqs)
		record := conversationStateRecord{ID: id, Key: key, Kind: update.Kind, Value: update.Value, SourceSeqs: append([]int64(nil), update.SourceSeqs...), SupersedesID: supersedes}
		if err := validateConversationStateRecord(record); err != nil {
			return nil, err
		}
		if existing, duplicate := nextByKey[key]; (duplicate && existing.ID != record.ID) || nextByID[id].ID != "" {
			return nil, fmt.Errorf("duplicate conversation state record")
		}
		nextByKey[key], nextByID[id] = record, record
	}
	for _, record := range previous {
		if !covered[record.ID] {
			return nil, fmt.Errorf("conversation state record was neither retained nor updated")
		}
	}
	out := make([]conversationStateRecord, 0, len(nextByKey))
	for _, record := range nextByKey {
		out = append(out, record)
	}
	sort.Slice(out, func(i, j int) bool {
		if conversationStateKindRank(out[i].Kind) != conversationStateKindRank(out[j].Kind) {
			return conversationStateKindRank(out[i].Kind) < conversationStateKindRank(out[j].Kind)
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

func conversationStateSourceText(values []int64) string {
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = strconv.FormatInt(value, 10)
	}
	return strings.Join(parts, ",")
}

func conversationStateVisibleRecord(record conversationStateRecord) string {
	metadata := record.Kind + ";id=" + record.ID + ";source_seq=" + conversationStateSourceText(record.SourceSeqs)
	if record.SupersedesID != "" {
		metadata += ";supersedes=" + record.SupersedesID
	}
	return "- [" + metadata + "] " + record.Value
}

func conversationStateContext(records []conversationStateRecord) string {
	if len(records) == 0 {
		return ""
	}
	var out strings.Builder
	currentKind := ""
	for _, record := range records {
		if record.Kind != currentKind {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(strings.ToUpper(record.Kind))
			out.WriteString(":\n")
			currentKind = record.Kind
		}
		out.WriteString(conversationStateVisibleRecord(record))
		out.WriteByte('\n')
	}
	return strings.TrimSpace(out.String())
}

func appendConversationSummaryContext(messages []agentsdk.ConversationModelMessage, authority agentsdk.ConversationAuthority, summary agentsdk.ConversationSummary, records []conversationStateRecord) ([]agentsdk.ConversationModelMessage, error) {
	if summary.ID == "" {
		return messages, nil
	}
	payload := map[string]any{
		"context_type":           "conversation_summary",
		"summary_id":             summary.ID,
		"summarized_through_seq": summary.ThroughSeq,
		"goal":                   summary.Content.Goal,
	}
	if state := conversationStateModelProjection(records); len(state) > 0 {
		payload["source_linked_state"] = state
	}
	message, err := conversationContextObjectMessage(conversationContextObjectSpec{
		Authority: authority, ConversationID: summary.ConversationID,
		IDPrefix: "summary", Kind: agentharness.ContextKindDerived, Trust: agentharness.ContextTrustUntrustedData,
		OriginClass: agentharness.ContextOriginDerivedData,
		Locator:     "conversation-summary:" + summary.ID,
		Revision:    summary.ID,
		Payload:     payload,
	})
	if err != nil {
		return nil, err
	}
	return append(messages, message), nil
}

func conversationSummaryContentBytes(content agentsdk.ConversationSummaryContent) (int, error) {
	raw, err := json.Marshal(content)
	if err != nil {
		return 0, fmt.Errorf("encode conversation summary content: %w", err)
	}
	return len(raw), nil
}

func removeConversationStateRecord(records []conversationStateRecord) ([]conversationStateRecord, error) {
	if len(records) == 0 {
		return records, nil
	}
	typeBytes, typeCounts := map[string]int{}, map[string]int{}
	for _, record := range records {
		encoded, err := encodeConversationStateRecord(record)
		if err != nil {
			return nil, fmt.Errorf("encode conversation state record for fitting: %w", err)
		}
		typeBytes[record.Kind] += len(encoded)
		typeCounts[record.Kind]++
	}
	removeKind := ""
	for _, kind := range conversationStateKindOrder {
		if typeCounts[kind] > 1 && (removeKind == "" || typeBytes[kind]*conversationStateRetentionWeights[removeKind] > typeBytes[removeKind]*conversationStateRetentionWeights[kind]) {
			removeKind = kind
		}
	}
	if removeKind == "" {
		for _, kind := range conversationStateKindOrder {
			if typeCounts[kind] > 0 && (removeKind == "" || typeBytes[kind]*conversationStateRetentionWeights[removeKind] > typeBytes[removeKind]*conversationStateRetentionWeights[kind]) {
				removeKind = kind
			}
		}
	}
	removeAt := -1
	removeBytes := 0
	oldest := int64(0)
	for index, record := range records {
		if record.Kind != removeKind {
			continue
		}
		encoded, err := encodeConversationStateRecord(record)
		if err != nil {
			return nil, fmt.Errorf("encode conversation state removal candidate: %w", err)
		}
		latest := record.SourceSeqs[len(record.SourceSeqs)-1]
		if removeAt < 0 || len(encoded) > removeBytes || len(encoded) == removeBytes && latest < oldest {
			removeAt, removeBytes, oldest = index, len(encoded), latest
		}
	}
	return append(records[:removeAt], records[removeAt+1:]...), nil
}

func fitConversationSummaryContent(content agentsdk.ConversationSummaryContent, maxBytes int) (agentsdk.ConversationSummaryContent, bool, error) {
	if maxBytes < 1 {
		return content, false, fmt.Errorf("invalid summary byte limit")
	}
	records, err := decodeConversationStateRecords(content)
	if err != nil {
		return content, false, err
	}
	contentBytes, err := conversationSummaryContentBytes(content)
	if err != nil {
		return content, false, err
	}
	if contentBytes <= maxBytes {
		return content, false, nil
	}
	// Broad prose is the primary recall layer. Auxiliary records may use only
	// the remaining envelope and are removed whole before prose is shortened.
	for len(records) > 0 {
		records, err = removeConversationStateRecord(records)
		if err != nil {
			return content, false, err
		}
		candidate, encodeErr := encodeConversationSummaryContent(content.Goal, records)
		if encodeErr != nil {
			return content, false, encodeErr
		}
		candidateBytes, sizeErr := conversationSummaryContentBytes(candidate)
		if sizeErr != nil {
			return content, false, sizeErr
		}
		if candidateBytes <= maxBytes {
			return candidate, true, nil
		}
	}
	words := strings.Fields(content.Goal)
	low, high, best := 1, len(words), ""
	for low <= high {
		mid := low + (high-low)/2
		candidate, encodeErr := encodeConversationSummaryContent(strings.Join(words[:mid], " "), nil)
		if encodeErr != nil {
			return content, false, encodeErr
		}
		candidateBytes, sizeErr := conversationSummaryContentBytes(candidate)
		if sizeErr != nil {
			return content, false, sizeErr
		}
		if candidateBytes <= maxBytes {
			best, low = candidate.Goal, mid+1
		} else {
			high = mid - 1
		}
	}
	if best != "" {
		fitted, encodeErr := encodeConversationSummaryContent(best, nil)
		return fitted, true, encodeErr
	}
	minimal, err := encodeConversationSummaryContent("Continue.", nil)
	if err != nil {
		return content, false, err
	}
	minimalBytes, sizeErr := conversationSummaryContentBytes(minimal)
	if sizeErr != nil {
		return content, false, sizeErr
	}
	if minimalBytes > maxBytes {
		return content, false, fmt.Errorf("summary envelope exceeds byte limit")
	}
	return minimal, true, nil
}
