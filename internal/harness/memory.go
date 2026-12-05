package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	MemoryRetrievalLexical = "lexical"
	MemoryRetrievalHybrid  = "hybrid"

	MemoryStatusCandidate    = "candidate"
	MemoryStatusActive       = "active"
	MemoryStatusSuperseded   = "superseded"
	MemoryStatusContradicted = "contradicted"
	MemoryStatusExpired      = "expired"
	MemoryStatusRetracted    = "retracted"

	MemoryDecisionSelected = "selected"
	MemoryDecisionExcluded = "excluded"

	MemoryCandidateDuplicate      = "duplicate"
	MemoryCandidateAutoApproved   = "auto_approved"
	MemoryCandidateReviewRequired = "review_required"
	MemoryCandidateNotSubmitted   = "not_submitted"
	MemoryCandidateFailed         = "failed"

	MemoryMaximumItems      = 32
	MemoryMaximumBytes      = 32 << 10
	MemoryMaximumRankItems  = 64
	MemoryMaximumRankBytes  = 64 << 10
	MemoryMaximumCandidates = 256
)

var (
	ErrMemoryPolicyInvalid   = errors.New("memory policy invalid")
	ErrMemoryRequestInvalid  = errors.New("memory request invalid")
	ErrMemoryResultInvalid   = errors.New("memory result invalid")
	ErrMemoryRankInvalid     = errors.New("memory rank result invalid")
	ErrMemorySnapshotInvalid = errors.New("memory snapshot invalid")
)

// MemoryPolicy is the immutable Harness capability bound. The Harness spec
// stores the deployment upper bound and the Run policy stores one narrowed
// value. Product requests may remove providers or capabilities, never add
// them after admission.
type MemoryPolicy struct {
	Enabled           bool     `json:"enabled"`
	Read              bool     `json:"read"`
	Write             bool     `json:"write"`
	ProviderKeys      []string `json:"provider_keys,omitempty"`
	RetrievalMode     string   `json:"retrieval_mode,omitempty"`
	RequiredPartition string   `json:"required_partition,omitempty"`
	MaxItems          int      `json:"max_items,omitempty"`
	MaxBytes          int      `json:"max_bytes,omitempty"`
}

func DisabledMemoryPolicy() MemoryPolicy { return MemoryPolicy{} }

func NewMemoryPolicy(policy MemoryPolicy) (MemoryPolicy, error) {
	policy.ProviderKeys = canonicalMemoryKeys(policy.ProviderKeys)
	if !policy.Valid() {
		return MemoryPolicy{}, ErrMemoryPolicyInvalid
	}
	return policy, nil
}

func (policy MemoryPolicy) Valid() bool {
	if !policy.Enabled {
		return !policy.Read && !policy.Write && len(policy.ProviderKeys) == 0 && policy.RetrievalMode == "" && policy.RequiredPartition == "" && policy.MaxItems == 0 && policy.MaxBytes == 0
	}
	if !policy.Read && !policy.Write || policy.Read && len(policy.ProviderKeys) == 0 || policy.MaxItems < 0 || policy.MaxItems > MemoryMaximumItems || policy.MaxBytes < 0 || policy.MaxBytes > MemoryMaximumBytes {
		return false
	}
	if policy.Read {
		if policy.RetrievalMode != MemoryRetrievalLexical && policy.RetrievalMode != MemoryRetrievalHybrid {
			return false
		}
	} else if policy.RetrievalMode != "" || policy.RequiredPartition != "" || policy.MaxItems != 0 || policy.MaxBytes != 0 {
		return false
	}
	if policy.RequiredPartition != "" && !stableSnapshotText(policy.RequiredPartition, 64) {
		return false
	}
	keys := canonicalMemoryKeys(policy.ProviderKeys)
	if len(keys) != len(policy.ProviderKeys) {
		return false
	}
	for index := range keys {
		if keys[index] != policy.ProviderKeys[index] || !stableSnapshotText(keys[index], 128) {
			return false
		}
	}
	return true
}

func (policy MemoryPolicy) Clone() MemoryPolicy {
	policy.ProviderKeys = append([]string(nil), policy.ProviderKeys...)
	return policy
}

func (policy MemoryPolicy) AllowsProvider(key string) bool {
	key = strings.TrimSpace(key)
	index := sort.SearchStrings(policy.ProviderKeys, key)
	if index < len(policy.ProviderKeys) && policy.ProviderKeys[index] == key {
		return true
	}
	wildcard := sort.SearchStrings(policy.ProviderKeys, "*")
	return wildcard < len(policy.ProviderKeys) && policy.ProviderKeys[wildcard] == "*"
}

func (policy MemoryPolicy) Narrows(upper MemoryPolicy) bool {
	if !policy.Valid() || !upper.Valid() {
		return false
	}
	if !policy.Enabled {
		return true
	}
	if !upper.Enabled || policy.Read && !upper.Read || policy.Write && !upper.Write || upper.RequiredPartition != "" && policy.RequiredPartition != upper.RequiredPartition {
		return false
	}
	if policy.RetrievalMode == MemoryRetrievalHybrid && upper.RetrievalMode != MemoryRetrievalHybrid {
		return false
	}
	if policy.MaxItems > effectiveMemoryItemLimit(upper) || policy.MaxBytes > effectiveMemoryByteLimit(upper) {
		return false
	}
	for _, key := range policy.ProviderKeys {
		if !upper.AllowsProvider(key) {
			return false
		}
	}
	return true
}

func canonicalMemoryKeys(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func effectiveMemoryItemLimit(policy MemoryPolicy) int {
	if policy.MaxItems > 0 {
		return policy.MaxItems
	}
	return min(8, MemoryMaximumItems)
}

func effectiveMemoryByteLimit(policy MemoryPolicy) int {
	if policy.MaxBytes > 0 {
		return policy.MaxBytes
	}
	return min(4096, MemoryMaximumBytes)
}

type MemoryRequest struct {
	RequestID             string            `json:"request_id"`
	Consumer              string            `json:"consumer"`
	RuntimeID             string            `json:"runtime_id,omitempty"`
	TenantID              string            `json:"tenant_id"`
	PrincipalID           string            `json:"principal_id"`
	RoleKey               string            `json:"role_key,omitempty"`
	AuthorizationRevision string            `json:"authorization_revision,omitempty"`
	Partitions            []MemoryPartition `json:"partitions,omitempty"`
	RunID                 string            `json:"run_id"`
	AttemptID             string            `json:"attempt_id"`
	Query                 string            `json:"query"`
	Policy                MemoryPolicy      `json:"policy"`
}

func (request MemoryRequest) Valid() bool {
	if !stableSnapshotText(request.RequestID, 255) || !stableSnapshotText(request.Consumer, 64) || !stableSnapshotText(request.TenantID, 255) || !stableSnapshotText(request.PrincipalID, 255) || !stableSnapshotText(request.RunID, 255) || !stableSnapshotText(request.AttemptID, 255) || len(request.Query) > 32<<10 || !request.Policy.Valid() || len(request.Partitions) > 32 {
		return false
	}
	for _, value := range []struct {
		value string
		limit int
	}{{request.RuntimeID, 255}, {request.RoleKey, 128}, {request.AuthorizationRevision, 255}} {
		if value.value != "" && !stableSnapshotText(value.value, value.limit) {
			return false
		}
	}
	seen := make(map[string]struct{}, len(request.Partitions))
	for _, partition := range request.Partitions {
		if !partition.Valid() {
			return false
		}
		key := partition.Kind + "\x00" + partition.Key
		if _, duplicate := seen[key]; duplicate {
			return false
		}
		seen[key] = struct{}{}
	}
	return request.Policy.RequiredPartition == "" || request.hasPartition(request.Policy.RequiredPartition, "", false)
}

type MemoryPartition struct {
	Kind     string  `json:"kind"`
	Key      string  `json:"key,omitempty"`
	Priority float64 `json:"priority"`
}

func (partition MemoryPartition) Valid() bool {
	return stableSnapshotText(partition.Kind, 64) && (partition.Key == "" || stableSnapshotText(partition.Key, 255)) && !math.IsNaN(partition.Priority) && !math.IsInf(partition.Priority, 0) && partition.Priority >= 0 && partition.Priority <= 1000
}

func (request MemoryRequest) hasPartition(kind, key string, exactKey bool) bool {
	for _, partition := range request.Partitions {
		if partition.Kind == kind && (!exactKey || partition.Key == key) {
			return true
		}
	}
	return false
}

type MemorySource struct {
	ProviderKey    string `json:"provider_key"`
	SourceID       string `json:"source_id,omitempty"`
	SourceRevision string `json:"source_revision,omitempty"`
	Kind           string `json:"kind,omitempty"`
	URI            string `json:"uri,omitempty"`
	CapturedAt     int64  `json:"captured_at,omitempty"`
}

type MemoryItem struct {
	ID              string       `json:"id"`
	ProviderKey     string       `json:"provider_key"`
	Revision        string       `json:"revision"`
	Kind            string       `json:"kind"`
	PartitionKind   string       `json:"scope"`
	PartitionKey    string       `json:"scope_id,omitempty"`
	Title           string       `json:"title"`
	Content         string       `json:"content"`
	AppliesTo       []string     `json:"applies_to,omitempty"`
	SupersedesID    string       `json:"supersedes_id,omitempty"`
	Status          string       `json:"status"`
	DoNotMention    bool         `json:"do_not_mention,omitempty"`
	GlobalRelevance bool         `json:"global_relevance,omitempty"`
	Importance      float64      `json:"importance,omitempty"`
	Confidence      float64      `json:"confidence,omitempty"`
	Relevance       float64      `json:"relevance,omitempty"`
	RelevanceSource string       `json:"relevance_source,omitempty"`
	Uncertainty     string       `json:"uncertainty,omitempty"`
	ValidFrom       int64        `json:"valid_from,omitempty"`
	ValidUntil      int64        `json:"valid_until,omitempty"`
	LastVerifiedAt  int64        `json:"last_verified_at,omitempty"`
	Source          MemorySource `json:"source"`
	UpdatedAt       int64        `json:"updated_at"`
}

func (item MemoryItem) Clone() MemoryItem {
	item.AppliesTo = append([]string(nil), item.AppliesTo...)
	return item
}

func (item MemoryItem) Valid() bool {
	if !stableSnapshotText(item.ID, 256) || !stableSnapshotText(item.ProviderKey, 128) || !stableSnapshotText(item.Revision, 128) || !stableSnapshotText(item.Kind, 128) || !stableSnapshotText(item.PartitionKind, 64) || !stableSnapshotText(item.Title, 256) || !validMemoryContent(item.Content, 4096) || len(item.PartitionKey) > 255 || len(item.AppliesTo) > 16 || len(item.SupersedesID) > 256 || item.SupersedesID == item.ID || len(item.Uncertainty) > 512 || !finiteMemoryUnit(item.Importance) || !finiteMemoryUnit(item.Confidence) || !finiteMemoryUnit(item.Relevance) || item.ValidFrom < 0 || item.ValidUntil < 0 || item.LastVerifiedAt < 0 || item.UpdatedAt < 0 || item.ValidFrom > 0 && item.ValidUntil > 0 && item.ValidUntil <= item.ValidFrom {
		return false
	}
	if item.RelevanceSource != "" && item.RelevanceSource != "provider" && item.RelevanceSource != "semantic_ranker" || item.Source.ProviderKey != item.ProviderKey || len(item.Source.SourceID) > 512 || len(item.Source.SourceRevision) > 128 || len(item.Source.Kind) > 128 || len(item.Source.URI) > 2048 || item.Source.CapturedAt < 0 {
		return false
	}
	for _, topic := range item.AppliesTo {
		if !stableSnapshotText(topic, 64) {
			return false
		}
	}
	return validMemoryStatus(item.Status)
}

type MemoryReceipt struct {
	ProviderKey string   `json:"provider_key"`
	MemoryID    string   `json:"memory_id"`
	Revision    string   `json:"revision"`
	Decision    string   `json:"decision"`
	Reasons     []string `json:"reasons"`
	Score       float64  `json:"score"`
	ContentHash Digest   `json:"content_hash"`
}

func (receipt MemoryReceipt) Valid() bool {
	if !stableSnapshotText(receipt.ProviderKey, 128) || !stableSnapshotText(receipt.MemoryID, 256) || !stableSnapshotText(receipt.Revision, 128) || receipt.Decision != MemoryDecisionSelected && receipt.Decision != MemoryDecisionExcluded || len(receipt.Reasons) == 0 || len(receipt.Reasons) > 8 || math.IsNaN(receipt.Score) || math.IsInf(receipt.Score, 0) || receipt.Score < 0 || receipt.Score > 10000 || !receipt.ContentHash.Valid() {
		return false
	}
	for _, reason := range receipt.Reasons {
		if !stableSnapshotText(reason, 64) || strings.ContainsAny(reason, "\x00\r\n\t") {
			return false
		}
	}
	return true
}

type MemoryProviderResult struct {
	ProviderKey string          `json:"provider_key"`
	Revision    string          `json:"revision"`
	Items       []MemoryItem    `json:"items"`
	Receipts    []MemoryReceipt `json:"receipts,omitempty"`
}

func (result MemoryProviderResult) Clone() MemoryProviderResult {
	result.Items = cloneMemoryItems(result.Items)
	result.Receipts = cloneMemoryReceipts(result.Receipts)
	return result
}

// MemoryResult is collection-shaped so resolving N providers is one provider
// boundary call. Enterprise adapters can use one backend batch query instead
// of the Harness looping over single-source methods.
type MemoryResult struct {
	RequestID string                 `json:"request_id"`
	Providers []MemoryProviderResult `json:"providers"`
}

func (result MemoryResult) Clone() MemoryResult {
	out := result
	out.Providers = make([]MemoryProviderResult, len(result.Providers))
	for index := range result.Providers {
		out.Providers[index] = result.Providers[index].Clone()
	}
	return out
}

type MemoryRankRequest struct {
	RequestID string        `json:"request_id"`
	Context   MemoryRequest `json:"context"`
	Items     []MemoryItem  `json:"items"`
}

type MemoryRankScore struct {
	ProviderKey string  `json:"provider_key"`
	MemoryID    string  `json:"memory_id"`
	Revision    string  `json:"revision"`
	Relevance   float64 `json:"relevance"`
}

type MemoryRankResult struct {
	RequestID string            `json:"request_id"`
	Ranker    string            `json:"ranker"`
	Scores    []MemoryRankScore `json:"scores"`
	Usage     map[string]any    `json:"usage,omitempty"`
}

type MemoryRankingEvidence struct {
	Ranker         string         `json:"ranker,omitempty"`
	CandidateCount int            `json:"candidate_count"`
	ScoreCount     int            `json:"score_count"`
	ScoresHash     Digest         `json:"scores_hash,omitempty"`
	Usage          map[string]any `json:"usage,omitempty"`
}

type MemorySnapshot struct {
	ID          string                 `json:"id"`
	Consumer    string                 `json:"consumer"`
	AttemptID   string                 `json:"attempt_id"`
	QueryHash   Digest                 `json:"query_hash"`
	ContentHash Digest                 `json:"content_hash"`
	Items       []MemoryItem           `json:"items"`
	Receipts    []MemoryReceipt        `json:"receipts"`
	Ranking     *MemoryRankingEvidence `json:"ranking,omitempty"`
	FrozenAt    int64                  `json:"frozen_at"`
}

func (snapshot MemorySnapshot) Clone() MemorySnapshot {
	snapshot.Items = cloneMemoryItems(snapshot.Items)
	snapshot.Receipts = cloneMemoryReceipts(snapshot.Receipts)
	if snapshot.Ranking != nil {
		ranking := *snapshot.Ranking
		ranking.Usage = cloneMemoryMap(ranking.Usage)
		snapshot.Ranking = &ranking
	}
	return snapshot
}

func (snapshot MemorySnapshot) Valid() bool {
	if !stableSnapshotText(snapshot.ID, 255) || !stableSnapshotText(snapshot.Consumer, 64) || !stableSnapshotText(snapshot.AttemptID, 255) || !snapshot.QueryHash.Valid() || !snapshot.ContentHash.Valid() || snapshot.FrozenAt <= 0 || len(snapshot.Items) > MemoryMaximumItems || len(snapshot.Receipts) > MemoryMaximumCandidates+MemoryMaximumItems {
		return false
	}
	for _, item := range snapshot.Items {
		if !item.Valid() {
			return false
		}
	}
	for _, receipt := range snapshot.Receipts {
		if !receipt.Valid() {
			return false
		}
	}
	if snapshot.Ranking != nil {
		ranking := snapshot.Ranking
		usage, err := json.Marshal(ranking.Usage)
		if ranking.Ranker != "" && !stableSnapshotText(ranking.Ranker, 128) || ranking.CandidateCount < 0 || ranking.CandidateCount > MemoryMaximumRankItems || ranking.ScoreCount < 0 || ranking.ScoreCount > ranking.CandidateCount || !ranking.ScoresHash.Valid() || err != nil || len(usage) > 16<<10 {
			return false
		}
	}
	contentHash, err := memorySnapshotContentHash(snapshot.Items, snapshot.Receipts)
	return err == nil && contentHash == snapshot.ContentHash
}

func NewMemorySnapshot(consumer, attemptID string, queryHash Digest, items []MemoryItem, receipts []MemoryReceipt, ranking *MemoryRankingEvidence, frozenAt int64, identitySeed string) (MemorySnapshot, error) {
	if !stableSnapshotText(consumer, 64) || !stableSnapshotText(attemptID, 255) || !queryHash.Valid() || frozenAt <= 0 || strings.TrimSpace(identitySeed) == "" {
		return MemorySnapshot{}, ErrMemorySnapshotInvalid
	}
	contentHash, err := memorySnapshotContentHash(items, receipts)
	if err != nil {
		return MemorySnapshot{}, err
	}
	idDigest := NewDigest([]byte(identitySeed + "\x00" + attemptID + "\x00" + string(queryHash) + "\x00" + string(contentHash)))
	snapshot := MemorySnapshot{
		ID: "memctx_" + string(idDigest[:32]), Consumer: consumer, AttemptID: attemptID,
		QueryHash: queryHash, ContentHash: contentHash, Items: cloneMemoryItems(items), Receipts: cloneMemoryReceipts(receipts), FrozenAt: frozenAt,
	}
	if ranking != nil {
		copy := *ranking
		usage, cloneErr := canonicalMemoryMap(ranking.Usage)
		if cloneErr != nil {
			return MemorySnapshot{}, fmt.Errorf("%w: encode ranking usage: %w", ErrMemorySnapshotInvalid, cloneErr)
		}
		copy.Usage = usage
		snapshot.Ranking = &copy
	}
	if !snapshot.Valid() {
		return MemorySnapshot{}, ErrMemorySnapshotInvalid
	}
	return snapshot, nil
}

type MemoryCandidate struct {
	ID             string       `json:"id"`
	ProviderKey    string       `json:"provider_key"`
	Kind           string       `json:"kind"`
	PartitionKind  string       `json:"scope"`
	PartitionKey   string       `json:"scope_id,omitempty"`
	Title          string       `json:"title"`
	Content        string       `json:"content"`
	AppliesTo      []string     `json:"applies_to,omitempty"`
	Confidence     float64      `json:"confidence"`
	Source         MemorySource `json:"source"`
	RequiresReview bool         `json:"requires_review"`
}

func (candidate MemoryCandidate) Valid() bool {
	if !stableSnapshotText(candidate.ID, 256) || !stableSnapshotText(candidate.ProviderKey, 128) || !stableSnapshotText(candidate.Kind, 128) || !stableSnapshotText(candidate.PartitionKind, 64) || len(candidate.PartitionKey) > 255 || !stableSnapshotText(candidate.Title, 256) || !validMemoryContent(candidate.Content, 4096) || len(candidate.AppliesTo) > 16 || !finiteMemoryUnit(candidate.Confidence) || candidate.Source.ProviderKey == "" || candidate.Source.ProviderKey != candidate.ProviderKey {
		return false
	}
	for _, topic := range candidate.AppliesTo {
		if !stableSnapshotText(topic, 64) {
			return false
		}
	}
	return true
}

// Memory content is untrusted data, not an identity field. It may contain the
// line and tab structure needed to preserve conversation or document meaning,
// while other control bytes remain invalid at the Harness boundary.
func validMemoryContent(value string, limit int) bool {
	if value == "" || len(value) > limit || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character == 0x7f || character < 0x20 && character != '\n' && character != '\r' && character != '\t' {
			return false
		}
	}
	return true
}

type CandidateRequest struct {
	RequestID  string            `json:"request_id"`
	Context    MemoryRequest     `json:"context"`
	Candidates []MemoryCandidate `json:"candidates"`
}

func (request CandidateRequest) Valid() bool {
	if !stableSnapshotText(request.RequestID, 255) || !request.Context.Valid() || !request.Context.Policy.Enabled || !request.Context.Policy.Write || len(request.Candidates) == 0 || len(request.Candidates) > MemoryMaximumCandidates {
		return false
	}
	seen := make(map[string]struct{}, len(request.Candidates))
	for _, candidate := range request.Candidates {
		if !candidate.Valid() {
			return false
		}
		if _, duplicate := seen[candidate.ID]; duplicate {
			return false
		}
		seen[candidate.ID] = struct{}{}
	}
	return true
}

type CandidateReceipt struct {
	CandidateID string `json:"candidate_id"`
	Disposition string `json:"disposition"`
	MemoryID    string `json:"memory_id,omitempty"`
	Revision    string `json:"revision,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func (receipt CandidateReceipt) Valid() bool {
	if !stableSnapshotText(receipt.CandidateID, 256) || len(receipt.MemoryID) > 256 || len(receipt.Revision) > 128 || len(receipt.Reason) > 512 {
		return false
	}
	switch receipt.Disposition {
	case MemoryCandidateDuplicate, MemoryCandidateAutoApproved, MemoryCandidateReviewRequired:
		return stableSnapshotText(receipt.MemoryID, 256) && stableSnapshotText(receipt.Revision, 128) && (receipt.Reason == "" || stableSnapshotText(receipt.Reason, 512))
	case MemoryCandidateNotSubmitted, MemoryCandidateFailed:
		return receipt.MemoryID == "" && receipt.Revision == "" && stableSnapshotText(receipt.Reason, 512)
	default:
		return false
	}
}

func cloneMemoryItems(values []MemoryItem) []MemoryItem {
	out := make([]MemoryItem, len(values))
	for index := range values {
		out[index] = values[index].Clone()
	}
	return out
}

func cloneMemoryReceipts(values []MemoryReceipt) []MemoryReceipt {
	out := make([]MemoryReceipt, len(values))
	for index := range values {
		out[index] = values[index]
		out[index].Reasons = append([]string(nil), values[index].Reasons...)
	}
	return out
}

func cloneMemoryMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = cloneMemoryJSONValue(item)
	}
	return out
}

func cloneMemoryJSONValue(value any) any {
	switch item := value.(type) {
	case map[string]any:
		return cloneMemoryMap(item)
	case []any:
		out := make([]any, len(item))
		for index := range item {
			out[index] = cloneMemoryJSONValue(item[index])
		}
		return out
	default:
		return item
	}
}

func canonicalMemoryMap(value map[string]any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func validMemoryStatus(status string) bool {
	switch status {
	case MemoryStatusCandidate, MemoryStatusActive, MemoryStatusSuperseded, MemoryStatusContradicted, MemoryStatusExpired, MemoryStatusRetracted:
		return true
	default:
		return false
	}
}

func finiteMemoryUnit(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 1
}

func memoryItemHash(item MemoryItem) (Digest, error) {
	raw, err := json.Marshal(memoryItemProjection(item))
	if err != nil {
		return "", fmt.Errorf("encode Memory item identity: %w", err)
	}
	return NewDigest(raw), nil
}

func MemoryItemDigest(item MemoryItem) (Digest, error) {
	if !item.Valid() {
		return "", ErrMemoryResultInvalid
	}
	return memoryItemHash(item)
}

func memoryItemProjection(item MemoryItem) any {
	return struct {
		ProviderKey     string   `json:"provider_key"`
		ID              string   `json:"id"`
		Revision        string   `json:"revision"`
		Kind            string   `json:"kind"`
		PartitionKind   string   `json:"scope"`
		PartitionKey    string   `json:"scope_id,omitempty"`
		Title           string   `json:"title"`
		Content         string   `json:"content"`
		AppliesTo       []string `json:"applies_to,omitempty"`
		Uncertainty     string   `json:"uncertainty,omitempty"`
		GlobalRelevance bool     `json:"global_relevance,omitempty"`
	}{item.ProviderKey, item.ID, item.Revision, item.Kind, item.PartitionKind, item.PartitionKey, item.Title, item.Content, append([]string(nil), item.AppliesTo...), item.Uncertainty, item.GlobalRelevance}
}

func memorySnapshotContentHash(items []MemoryItem, receipts []MemoryReceipt) (Digest, error) {
	// A Memory snapshot is a collection identity. nil and an empty collection
	// therefore have the same meaning and must not produce different hashes
	// after clone, JSON round-trip, or persistence.
	items = append([]MemoryItem{}, items...)
	receipts = append([]MemoryReceipt{}, receipts...)
	raw, err := json.Marshal(struct {
		Items    []MemoryItem    `json:"items"`
		Receipts []MemoryReceipt `json:"receipts"`
	}{items, receipts})
	if err != nil {
		return "", fmt.Errorf("encode Memory snapshot identity: %w", err)
	}
	return NewDigest(raw), nil
}
