package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	ModelMemoryProjectionHandlerKey     = "enterprise.conversation.model-memory"
	ModelMemoryStartProjectionContract  = "enterprise.conversation.model-memory-start"
	ModelMemorySettleProjectionContract = "enterprise.conversation.model-memory-settle"
)

// ModelMemoryIdentity is the exact frozen identity which a model adapter may
// declare as adopted. Content is deliberately absent: the Effect contract
// accepts only identities already selected into the immutable Memory snapshot.
type ModelMemoryIdentity struct {
	ProviderKey string `json:"provider_key"`
	MemoryID    string `json:"memory_id"`
	Revision    string `json:"revision"`
	ContentHash string `json:"content_hash"`
}

// ModelMemorySelection is the narrow sidecar carried by every Model Effect,
// including execution-step requests whose SDK DTO intentionally has no
// MemoryContext field. It contains identities only and never duplicates
// Memory content.
type ModelMemorySelection struct {
	SnapshotID  string                `json:"snapshot_id"`
	ContentHash string                `json:"content_hash"`
	Selected    []ModelMemoryIdentity `json:"selected"`
}

func (selection ModelMemorySelection) Valid() bool {
	if !stableEnterpriseText(selection.SnapshotID, 255) || !harness.Digest(selection.ContentHash).Valid() || len(selection.Selected) == 0 || len(selection.Selected) > 256 {
		return false
	}
	seen := make(map[string]bool, len(selection.Selected))
	for _, identity := range selection.Selected {
		if !identity.Valid() || seen[identity.key()] {
			return false
		}
		seen[identity.key()] = true
	}
	return true
}

func (selection ModelMemorySelection) Equal(other ModelMemorySelection) bool {
	if selection.SnapshotID != other.SnapshotID || selection.ContentHash != other.ContentHash || len(selection.Selected) != len(other.Selected) {
		return false
	}
	for index := range selection.Selected {
		if selection.Selected[index] != other.Selected[index] {
			return false
		}
	}
	return true
}

func NewModelMemorySelection(snapshot *agentsdk.MemoryContextSnapshot) (*ModelMemorySelection, error) {
	if snapshot == nil {
		return nil, nil
	}
	selection := &ModelMemorySelection{SnapshotID: snapshot.ID, ContentHash: strings.ToLower(snapshot.ContentHash), Selected: make([]ModelMemoryIdentity, 0, len(snapshot.Receipts))}
	seen := make(map[string]bool, len(snapshot.Receipts))
	for _, receipt := range snapshot.Receipts {
		if receipt.Decision != agentsdk.AgentMemoryDecisionSelected {
			continue
		}
		identity := ModelMemoryIdentity{ProviderKey: receipt.ProviderKey, MemoryID: receipt.MemoryID, Revision: receipt.Revision, ContentHash: strings.ToLower(receipt.ContentHash)}
		if !identity.Valid() || seen[identity.key()] {
			return nil, ErrModelEffectInvalid
		}
		seen[identity.key()] = true
		selection.Selected = append(selection.Selected, identity)
	}
	if len(selection.Selected) == 0 {
		return nil, nil
	}
	if !selection.Valid() {
		return nil, ErrModelEffectInvalid
	}
	return selection, nil
}

func (identity ModelMemoryIdentity) Valid() bool {
	return stableEnterpriseText(identity.ProviderKey, 128) && stableEnterpriseText(identity.MemoryID, 255) &&
		stableEnterpriseText(identity.Revision, 128) && harness.Digest(identity.ContentHash).Valid()
}

func (identity ModelMemoryIdentity) key() string {
	return identity.ProviderKey + "\x00" + identity.MemoryID + "\x00" + identity.Revision + "\x00" + identity.ContentHash
}

// ModelMemoryInput is one final model input after application hydration. A
// provider implementing ModelMemoryEvidenceProvider must encode Full and
// Baseline through the same production protocol encoder in one batch call.
type ModelMemoryInput struct {
	Request *agentsdk.ConversationModelRequest `json:"request,omitempty"`
	Step    *agentsdk.ConversationStepRequest  `json:"step,omitempty"`
}

func (input ModelMemoryInput) Valid() bool { return (input.Request != nil) != (input.Step != nil) }

// ModelMemoryEvidenceRequest contains both exact-token inputs and the actual
// model output. Baseline differs only by removal of the one frozen Memory
// context fragment; it is never reconstructed from answer text.
type ModelMemoryEvidenceRequest struct {
	Mode          string                             `json:"mode"`
	ModelIdentity agentsdk.ConversationModelIdentity `json:"model_identity"`
	Full          ModelMemoryInput                   `json:"full"`
	Baseline      ModelMemoryInput                   `json:"baseline"`
	Selected      []ModelMemoryIdentity              `json:"selected"`
	Result        *agentsdk.ConversationModelResult  `json:"result,omitempty"`
	StepResult    *agentsdk.ConversationStepResult   `json:"step_result,omitempty"`
}

func (request ModelMemoryEvidenceRequest) Valid() bool {
	if !request.Full.Valid() || !request.Baseline.Valid() || len(request.Selected) == 0 || len(request.Selected) > 256 {
		return false
	}
	if (request.Full.Request != nil) != (request.Baseline.Request != nil) || (request.Full.Step != nil) != (request.Baseline.Step != nil) {
		return false
	}
	if request.ModelIdentity.Provider == "" || request.ModelIdentity.Protocol == "" || request.ModelIdentity.Model == "" {
		return false
	}
	switch request.Mode {
	case ModelEffectModeReply, ModelEffectModeSummary:
		if request.Result == nil || request.StepResult != nil || request.Full.Request == nil {
			return false
		}
	case ModelEffectModeExecution:
		if request.Result != nil || request.StepResult == nil || request.Full.Step == nil {
			return false
		}
	default:
		return false
	}
	seen := make(map[string]bool, len(request.Selected))
	for _, identity := range request.Selected {
		if !identity.Valid() || seen[identity.key()] {
			return false
		}
		seen[identity.key()] = true
	}
	return true
}

// ModelMemoryEvidenceProvider is optional. Absence means unknown. An
// implementation must measure both inputs using one exact tokenizer batch and
// return adoption only when the provider/model explicitly supplied it.
type ModelMemoryEvidenceProvider interface {
	CollectConversationMemoryEvidence(context.Context, ModelMemoryEvidenceRequest) (ModelMemoryEvidenceClaims, error)
}

type ModelMemoryTokenClaims struct {
	TokenizerIdentity      string         `json:"tokenizer_identity"`
	TokenizerVersion       string         `json:"tokenizer_version"`
	FullProviderDigest     harness.Digest `json:"full_provider_digest"`
	BaselineProviderDigest harness.Digest `json:"baseline_provider_digest"`
	FullTokens             int64          `json:"full_tokens"`
	BaselineTokens         int64          `json:"baseline_tokens"`
}

func (claims ModelMemoryTokenClaims) Valid() bool {
	return stableEnterpriseText(claims.TokenizerIdentity, 255) && stableEnterpriseText(claims.TokenizerVersion, 128) &&
		claims.FullProviderDigest.Valid() && claims.BaselineProviderDigest.Valid() &&
		claims.FullTokens >= claims.BaselineTokens && claims.BaselineTokens >= 0
}

type ModelMemoryEvidenceClaims struct {
	Tokens        *ModelMemoryTokenClaims `json:"tokens,omitempty"`
	AdoptionKnown bool                    `json:"adoption_known"`
	Adopted       []ModelMemoryIdentity   `json:"adopted,omitempty"`
}

func (claims ModelMemoryEvidenceClaims) Valid() bool {
	if claims.Tokens != nil && !claims.Tokens.Valid() || !claims.AdoptionKnown && len(claims.Adopted) > 0 || len(claims.Adopted) > 256 {
		return false
	}
	seen := make(map[string]bool, len(claims.Adopted))
	for _, identity := range claims.Adopted {
		if !identity.Valid() || seen[identity.key()] {
			return false
		}
		seen[identity.key()] = true
	}
	return true
}

type ModelMemoryTokenEvidence struct {
	ModelIdentity          agentsdk.ConversationModelIdentity `json:"model_identity"`
	TokenizerIdentity      string                             `json:"tokenizer_identity"`
	TokenizerVersion       string                             `json:"tokenizer_version"`
	FullProviderDigest     harness.Digest                     `json:"full_provider_digest"`
	BaselineProviderDigest harness.Digest                     `json:"baseline_provider_digest"`
	FullTokens             int64                              `json:"full_tokens"`
	BaselineTokens         int64                              `json:"baseline_tokens"`
	SelectedTokens         int64                              `json:"selected_tokens"`
}

func (evidence ModelMemoryTokenEvidence) Valid() bool {
	claims := ModelMemoryTokenClaims{
		TokenizerIdentity: evidence.TokenizerIdentity, TokenizerVersion: evidence.TokenizerVersion,
		FullProviderDigest: evidence.FullProviderDigest, BaselineProviderDigest: evidence.BaselineProviderDigest,
		FullTokens: evidence.FullTokens, BaselineTokens: evidence.BaselineTokens,
	}
	return claims.Valid() && evidence.SelectedTokens == evidence.FullTokens-evidence.BaselineTokens &&
		evidence.ModelIdentity.Provider != "" && evidence.ModelIdentity.Protocol != "" && evidence.ModelIdentity.Model != ""
}

type ModelMemoryAdoptionReceipt struct {
	ModelMemoryIdentity
	EffectID     harness.EffectID `json:"effect_id"`
	RunAttempt   int              `json:"run_attempt"`
	Step         int              `json:"step"`
	ModelAttempt int              `json:"model_attempt"`
	ResultDigest harness.Digest   `json:"result_digest"`
}

func (receipt ModelMemoryAdoptionReceipt) Valid() bool {
	return receipt.ModelMemoryIdentity.Valid() && stableEnterpriseText(string(receipt.EffectID), 255) &&
		receipt.RunAttempt > 0 && receipt.Step >= -4096 && receipt.Step <= 4096 && receipt.ModelAttempt > 0 && receipt.ModelAttempt <= 1024 && receipt.ResultDigest.Valid()
}

// ModelMemoryEvidence is sealed by the Model Effect handler. Provider claims
// cannot choose their Effect, attempt coordinate or result digest binding.
type ModelMemoryEvidence struct {
	Tokens        *ModelMemoryTokenEvidence    `json:"tokens,omitempty"`
	AdoptionKnown bool                         `json:"adoption_known"`
	Adoptions     []ModelMemoryAdoptionReceipt `json:"adoptions,omitempty"`
}

func (evidence ModelMemoryEvidence) Valid() bool {
	if evidence.Tokens != nil && !evidence.Tokens.Valid() || !evidence.AdoptionKnown && len(evidence.Adoptions) > 0 || len(evidence.Adoptions) > 256 {
		return false
	}
	seen := make(map[string]bool, len(evidence.Adoptions))
	for _, receipt := range evidence.Adoptions {
		if !receipt.Valid() || seen[receipt.ModelMemoryIdentity.key()] {
			return false
		}
		seen[receipt.ModelMemoryIdentity.key()] = true
	}
	return true
}

func sealModelMemoryEvidence(request ModelEffectRequest, effectID harness.EffectID, resultDigest harness.Digest, claims *ModelMemoryEvidenceClaims) (*ModelMemoryEvidence, error) {
	if claims == nil {
		return nil, nil
	}
	if !claims.Valid() || !resultDigest.Valid() || !stableEnterpriseText(string(effectID), 255) {
		return nil, ErrModelEffectInvalid
	}
	selected, err := selectedModelMemoryIdentities(request)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(selected))
	for _, identity := range selected {
		allowed[identity.key()] = true
	}
	evidence := &ModelMemoryEvidence{AdoptionKnown: claims.AdoptionKnown}
	if claims.Tokens != nil {
		tokens := *claims.Tokens
		evidence.Tokens = &ModelMemoryTokenEvidence{
			ModelIdentity: request.Control.Model.Identity, TokenizerIdentity: tokens.TokenizerIdentity, TokenizerVersion: tokens.TokenizerVersion,
			FullProviderDigest: tokens.FullProviderDigest, BaselineProviderDigest: tokens.BaselineProviderDigest,
			FullTokens: tokens.FullTokens, BaselineTokens: tokens.BaselineTokens, SelectedTokens: tokens.FullTokens - tokens.BaselineTokens,
		}
	}
	if len(claims.Adopted) > 0 {
		evidence.Adoptions = make([]ModelMemoryAdoptionReceipt, len(claims.Adopted))
		for index, identity := range claims.Adopted {
			if !allowed[identity.key()] {
				return nil, fmt.Errorf("%w: adopted Memory identity was not selected", ErrModelEffectInvalid)
			}
			evidence.Adoptions[index] = ModelMemoryAdoptionReceipt{
				ModelMemoryIdentity: identity, EffectID: effectID, RunAttempt: request.Scope.RunAttempt,
				Step: request.Scope.Step, ModelAttempt: request.Scope.ModelAttempt, ResultDigest: resultDigest,
			}
		}
	}
	if !evidence.Valid() {
		return nil, ErrModelEffectInvalid
	}
	return evidence, nil
}

func selectedModelMemoryIdentities(request ModelEffectRequest) ([]ModelMemoryIdentity, error) {
	if request.Memory == nil {
		return nil, nil
	}
	if !request.Memory.Valid() {
		return nil, ErrModelEffectInvalid
	}
	return append([]ModelMemoryIdentity(nil), request.Memory.Selected...), nil
}

// SelectedModelMemoryIdentities exposes the frozen identity set to the
// application adapter without exposing snapshot content to persistence.
func SelectedModelMemoryIdentities(request ModelEffectRequest) ([]ModelMemoryIdentity, error) {
	identities, err := selectedModelMemoryIdentities(request)
	if err != nil {
		return nil, err
	}
	return append([]ModelMemoryIdentity(nil), identities...), nil
}

func validModelMemorySelectionBinding(request ModelEffectRequest) bool {
	if request.Memory == nil {
		return true
	}
	if !request.Memory.Valid() {
		return false
	}
	if request.Request != nil {
		selection, err := NewModelMemorySelection(request.Request.MemoryContext)
		if err != nil || selection == nil || !request.Memory.Equal(*selection) {
			return false
		}
	}
	wantLocator := "memory-snapshot:" + request.Memory.SnapshotID
	count := 0
	match := func(role, content string) {
		if role != harness.ContextDataRole {
			return
		}
		fragment, err := harness.DecodeContextDataFragment([]byte(content))
		if err == nil && fragment.Origin().Locator == wantLocator && fragment.Origin().Revision == request.Memory.ContentHash {
			count++
		}
	}
	if request.Request != nil {
		for _, message := range request.Request.Messages {
			match(message.Role, message.Content)
		}
	} else if request.Step != nil {
		for _, message := range request.Step.Messages {
			match(message.Role, message.Content)
		}
	}
	return count == 1
}

type ModelMemoryProjectionScope struct {
	Authority      agentsdk.ConversationAuthority `json:"authority"`
	ConversationID string                         `json:"conversation_id"`
	RunID          string                         `json:"run_id"`
	LeaseOwner     string                         `json:"lease_owner"`
	Fence          int64                          `json:"fence"`
}

func (scope ModelMemoryProjectionScope) Valid() bool {
	return scope.Authority.Known && stableEnterpriseText(scope.Authority.RuntimeID, 255) && stableEnterpriseText(scope.Authority.TenantID, 255) &&
		stableEnterpriseText(scope.Authority.UserID, 255) && stableEnterpriseText(scope.ConversationID, 96) && stableEnterpriseText(scope.RunID, 255) &&
		stableEnterpriseText(scope.LeaseOwner, 255) && scope.Fence > 0
}

type ModelMemoryStartItem struct {
	EffectID      harness.EffectID `json:"effect_id"`
	RunAttempt    int              `json:"run_attempt"`
	Step          int              `json:"step"`
	ModelAttempt  int              `json:"model_attempt"`
	SelectedCount int              `json:"selected_count"`
}

func (item ModelMemoryStartItem) Valid() bool {
	return stableEnterpriseText(string(item.EffectID), 255) && item.RunAttempt > 0 && item.Step >= -4096 && item.Step <= 4096 &&
		item.ModelAttempt > 0 && item.ModelAttempt <= 1024 && item.SelectedCount > 0 && item.SelectedCount <= 256
}

type ModelMemoryStartProjection struct {
	Scope ModelMemoryProjectionScope `json:"scope"`
	Items []ModelMemoryStartItem     `json:"items"`
}

func (projection ModelMemoryStartProjection) Valid() bool {
	if !projection.Scope.Valid() || len(projection.Items) == 0 || len(projection.Items) > 500 {
		return false
	}
	seen := make(map[harness.EffectID]bool, len(projection.Items))
	for _, item := range projection.Items {
		if !item.Valid() || seen[item.EffectID] {
			return false
		}
		seen[item.EffectID] = true
	}
	return true
}

type ModelMemorySettleItem struct {
	ModelMemoryStartItem
	Tokens        *ModelMemoryTokenEvidence    `json:"tokens,omitempty"`
	AdoptionKnown bool                         `json:"adoption_known"`
	Adoptions     []ModelMemoryAdoptionReceipt `json:"adoptions,omitempty"`
}

func (item ModelMemorySettleItem) Valid() bool {
	evidence := ModelMemoryEvidence{Tokens: item.Tokens, AdoptionKnown: item.AdoptionKnown, Adoptions: item.Adoptions}
	if !item.ModelMemoryStartItem.Valid() || !evidence.Valid() || len(item.Adoptions) > item.SelectedCount {
		return false
	}
	for _, receipt := range item.Adoptions {
		if receipt.EffectID != item.EffectID || receipt.RunAttempt != item.RunAttempt || receipt.Step != item.Step || receipt.ModelAttempt != item.ModelAttempt {
			return false
		}
	}
	return true
}

type ModelMemorySettleProjection struct {
	Scope ModelMemoryProjectionScope `json:"scope"`
	Items []ModelMemorySettleItem    `json:"items"`
}

func (projection ModelMemorySettleProjection) Valid() bool {
	if !projection.Scope.Valid() || len(projection.Items) == 0 || len(projection.Items) > 500 {
		return false
	}
	seen := make(map[harness.EffectID]bool, len(projection.Items))
	for _, item := range projection.Items {
		if !item.Valid() || seen[item.EffectID] {
			return false
		}
		seen[item.EffectID] = true
	}
	return true
}

// CompileModelMemoryStartProjection marks only attempts whose frozen request
// contains at least one exactly identified selected Memory item. It compiles a
// collection in memory and performs no persistence or provider I/O.
func CompileModelMemoryStartProjection(scope ModelMemoryProjectionScope, prepared []harness.PreparedEffect) (ModelMemoryStartProjection, bool, error) {
	if !scope.Valid() || len(prepared) == 0 || len(prepared) > 500 {
		return ModelMemoryStartProjection{}, false, ErrModelEffectInvalid
	}
	projection := ModelMemoryStartProjection{Scope: scope, Items: make([]ModelMemoryStartItem, 0, len(prepared))}
	for _, effect := range prepared {
		request, err := DecodeModelEffectRequest(effect.Request())
		if err != nil {
			return ModelMemoryStartProjection{}, false, err
		}
		if request.Scope.Authority != scope.Authority || request.Scope.ConversationID != scope.ConversationID || request.Scope.RunID != scope.RunID {
			return ModelMemoryStartProjection{}, false, ErrModelEffectInvalid
		}
		selected, err := selectedModelMemoryIdentities(request)
		if err != nil {
			return ModelMemoryStartProjection{}, false, err
		}
		if len(selected) == 0 {
			continue
		}
		projection.Items = append(projection.Items, ModelMemoryStartItem{
			EffectID: effect.Request().ID, RunAttempt: request.Scope.RunAttempt, Step: request.Scope.Step,
			ModelAttempt: request.Scope.ModelAttempt, SelectedCount: len(selected),
		})
	}
	if len(projection.Items) == 0 {
		return ModelMemoryStartProjection{}, false, nil
	}
	if !projection.Valid() {
		return ModelMemoryStartProjection{}, false, ErrModelEffectInvalid
	}
	return projection, true, nil
}

func CompileModelMemorySettleProjection(scope ModelMemoryProjectionScope, prepared []harness.PreparedEffect, outcomes []harnessports.EffectExecutionOutcome, settlements []harness.EffectSettlement) (ModelMemorySettleProjection, bool, error) {
	start, enabled, err := CompileModelMemoryStartProjection(scope, prepared)
	if err != nil || !enabled {
		return ModelMemorySettleProjection{}, enabled, err
	}
	if len(outcomes) != len(prepared) || len(settlements) != len(prepared) {
		return ModelMemorySettleProjection{}, false, ErrModelEffectInvalid
	}
	byEffect := make(map[harness.EffectID]ModelMemoryStartItem, len(start.Items))
	for _, item := range start.Items {
		byEffect[item.EffectID] = item
	}
	projection := ModelMemorySettleProjection{Scope: scope, Items: make([]ModelMemorySettleItem, 0, len(start.Items))}
	for index, effect := range prepared {
		effectID := effect.Request().ID
		startItem, eligible := byEffect[effectID]
		if outcomes[index].Index != index || outcomes[index].EffectID != effectID || settlements[index].EffectID != effectID {
			return ModelMemorySettleProjection{}, false, ErrModelEffectInvalid
		}
		if !eligible {
			continue
		}
		item := ModelMemorySettleItem{ModelMemoryStartItem: startItem}
		if settlements[index].Outcome == harness.EffectOutcomeSucceeded {
			decoded, decodeErr := DecodeModelEffectResult(outcomes[index].Result)
			if decodeErr != nil {
				return ModelMemorySettleProjection{}, false, decodeErr
			}
			if decoded.MemoryEvidence != nil {
				item.Tokens = decoded.MemoryEvidence.Tokens
				item.AdoptionKnown = decoded.MemoryEvidence.AdoptionKnown
				item.Adoptions = append([]ModelMemoryAdoptionReceipt(nil), decoded.MemoryEvidence.Adoptions...)
			}
		}
		projection.Items = append(projection.Items, item)
	}
	if !projection.Valid() {
		return ModelMemorySettleProjection{}, false, ErrModelEffectInvalid
	}
	return projection, true, nil
}

func modelMemoryOutputDigest(mode string, result *agentsdk.ConversationModelResult, step *agentsdk.ConversationStepResult) (harness.Digest, error) {
	raw, err := json.Marshal(struct {
		Mode   string                            `json:"mode"`
		Result *agentsdk.ConversationModelResult `json:"result,omitempty"`
		Step   *agentsdk.ConversationStepResult  `json:"step,omitempty"`
	}{Mode: mode, Result: result, Step: step})
	if err != nil {
		return "", fmt.Errorf("encode Model Memory result binding: %w", err)
	}
	return harness.NewDigest(raw), nil
}
