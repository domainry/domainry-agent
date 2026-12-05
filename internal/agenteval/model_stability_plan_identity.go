package agenteval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const ModelStabilityPlanIdentityVersion = "agenteval-model-stability-plan-identity-1"

// ModelStabilityPlanIdentity is the bounded, immutable identity of the Plan
// used by a repeated live evaluation. It deliberately stores the coordinates
// needed to attribute a failure while binding the complete Plan by digest;
// scenario inputs and Provider payloads never enter this detached value.
type ModelStabilityPlanIdentity struct {
	Version               string `json:"version"`
	SuiteID               string `json:"suite_id"`
	Split                 string `json:"split"`
	DatasetVersion        string `json:"dataset_version"`
	ConfigVersion         string `json:"config_version"`
	SourceCommit          string `json:"source_commit"`
	Frozen                bool   `json:"frozen"`
	BaselineConfigVersion string `json:"baseline_config_version"`
	DomainryConfigVersion string `json:"domainry_config_version"`
	DatasetSHA256         string `json:"dataset_sha256,omitempty"`
	MethodSHA256          string `json:"method_sha256,omitempty"`
	ScorerVersion         string `json:"scorer_version,omitempty"`
	PlanSHA256            string `json:"plan_sha256"`
	Model                 Model  `json:"model"`
}

// NewModelStabilityPlanIdentity validates and binds a complete Plan before a
// Driver can be constructed. Model-stability evidence represents one model;
// mixing model identities across scenarios would make the aggregate metric
// and an early failure marker ambiguous, so it is rejected at preflight.
func NewModelStabilityPlanIdentity(plan Plan) (ModelStabilityPlanIdentity, error) {
	if err := ValidatePlan(plan); err != nil {
		return ModelStabilityPlanIdentity{}, fmt.Errorf("validate model stability Plan identity: %w", err)
	}
	model := plan.Cases[0].Model
	for index := 1; index < len(plan.Cases); index++ {
		if plan.Cases[index].Model != model {
			return ModelStabilityPlanIdentity{}, fmt.Errorf("model stability Plan requires one frozen model identity")
		}
	}
	armVersions := make(map[string]string, len(plan.Arms))
	for _, arm := range plan.Arms {
		armVersions[strings.TrimSpace(arm.Arm)] = strings.TrimSpace(arm.ConfigVersion)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return ModelStabilityPlanIdentity{}, fmt.Errorf("encode model stability Plan identity: %w", err)
	}
	digest := sha256.Sum256(raw)
	identity := ModelStabilityPlanIdentity{
		Version: ModelStabilityPlanIdentityVersion,
		SuiteID: strings.TrimSpace(plan.ID), Split: strings.TrimSpace(plan.Split),
		DatasetVersion: strings.TrimSpace(plan.DatasetVersion), ConfigVersion: strings.TrimSpace(plan.ConfigVersion),
		SourceCommit: strings.TrimSpace(plan.SourceCommit), Frozen: plan.Frozen,
		BaselineConfigVersion: armVersions[ArmBaseline], DomainryConfigVersion: armVersions[ArmDomainry],
		DatasetSHA256: plan.Provenance.DatasetSHA256, MethodSHA256: plan.Provenance.MethodSHA256,
		ScorerVersion: strings.TrimSpace(plan.Provenance.ScorerVersion),
		PlanSHA256:    hex.EncodeToString(digest[:]), Model: model,
	}
	if err = identity.Validate(); err != nil {
		return ModelStabilityPlanIdentity{}, err
	}
	return identity, nil
}

// Validate rejects forged or incomplete failure coordinates after decoding.
func (identity ModelStabilityPlanIdentity) Validate() error {
	if identity.Version != ModelStabilityPlanIdentityVersion || strings.TrimSpace(identity.SuiteID) == "" ||
		(identity.Split != "development" && identity.Split != "holdout") || strings.TrimSpace(identity.DatasetVersion) == "" ||
		strings.TrimSpace(identity.ConfigVersion) == "" || strings.TrimSpace(identity.SourceCommit) == "" ||
		strings.TrimSpace(identity.BaselineConfigVersion) == "" || strings.TrimSpace(identity.DomainryConfigVersion) == "" ||
		!validSHA256(identity.PlanSHA256) {
		return fmt.Errorf("model stability Plan identity is incomplete")
	}
	if strings.TrimSpace(identity.Model.Provider) == "" || strings.TrimSpace(identity.Model.Protocol) == "" ||
		strings.TrimSpace(identity.Model.Model) == "" || strings.TrimSpace(identity.Model.Fingerprint) == "" {
		return fmt.Errorf("model stability Plan model identity is incomplete")
	}
	provenanceEmpty := identity.DatasetSHA256 == "" && identity.MethodSHA256 == "" && identity.ScorerVersion == ""
	provenanceValid := validSHA256(identity.DatasetSHA256) && validSHA256(identity.MethodSHA256) && strings.TrimSpace(identity.ScorerVersion) != ""
	if !provenanceEmpty && !provenanceValid {
		return fmt.Errorf("model stability Plan provenance is incomplete")
	}
	if identity.Split == "holdout" && (!identity.Frozen || !provenanceValid) {
		return fmt.Errorf("model stability Holdout Plan identity is not frozen")
	}
	return nil
}
