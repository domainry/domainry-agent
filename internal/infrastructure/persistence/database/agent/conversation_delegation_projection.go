package agent

import (
	"encoding/json"
	"fmt"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
)

// conversationDelegationProjectionColumns are the mutable identity, query,
// CAS and recovery facts of a Delegation. They are the only source of truth
// for these values; payload_json contains only the remaining aggregate value.
var conversationDelegationProjectionColumns = []string{
	"link_id", "owner_user_id", "scope_key", "conversation_id",
	"source_conversation_id", "root_conversation_id", "status", "revision",
	"created_at", "updated_at", "payload_json",
}

type conversationDelegationPayload struct {
	SubjectExited            bool                                    `json:"subject_exited,omitempty"`
	ParticipantsRevision     int64                                   `json:"participants_revision,omitempty"`
	Participants             []sdk.ConversationDelegationParticipant `json:"participants,omitempty"`
	ExecutionSubject         *sdk.ConversationExecutionSubject       `json:"execution_subject,omitempty"`
	Disagreements            []sdk.ConversationDisagreementSummary   `json:"disagreements,omitempty"`
	DisagreementsOmitted     bool                                    `json:"disagreements_omitted,omitempty"`
	Verification             *sdk.ConversationDeliveryVerification   `json:"verification,omitempty"`
	AssignmentNumber         int64                                   `json:"assignment_number,omitempty"`
	Handoff                  *sdk.ConversationDelegationHandoff      `json:"handoff,omitempty"`
	StructuredInput          *sdk.ConversationStructuredInput        `json:"structured_input,omitempty"`
	InputSource              *sdk.ConversationRunReference           `json:"input_source,omitempty"`
	Dependencies             []sdk.ConversationTaskDependency        `json:"dependencies"`
	PendingChanges           []sdk.ConversationRequirementChange     `json:"pending_changes"`
	AgreementRevision        int64                                   `json:"agreement_revision,omitempty"`
	AdoptedAgreementRevision int64                                   `json:"adopted_agreement_revision"`
	AdoptedAt                *time.Time                              `json:"adopted_at,omitempty"`
	BriefSource              *sdk.ConversationRunReference           `json:"brief_source,omitempty"`
	Requirements             sdk.ConversationAgentRequirements       `json:"requirements,omitempty"`
	WorkBudget               *sdk.ConversationWorkBudget             `json:"work_budget,omitempty"`
	WorkUsage                *sdk.ConversationWorkUsage              `json:"work_usage,omitempty"`
	SourceAgent              *sdk.ConversationAgentSnapshot          `json:"source_agent,omitempty"`
	Model                    *sdk.ConversationModelSelection         `json:"model,omitempty"`
	ModelExplicit            bool                                    `json:"model_explicit,omitempty"`
	FromAgentID              string                                  `json:"from_agent_id"`
	ToAgentID                string                                  `json:"to_agent_id"`
	SourceRunID              string                                  `json:"source_run_id,omitempty"`
	TaskID                   string                                  `json:"task_id"`
	Purpose                  string                                  `json:"purpose"`
	Brief                    sdk.ConversationTaskBrief               `json:"brief"`
	Input                    string                                  `json:"input"`
	Budget                   sdk.ConversationTaskBudget              `json:"budget"`
	OutputSchema             json.RawMessage                         `json:"output_schema,omitempty"`
	Delivery                 *sdk.ConversationDelegationDelivery     `json:"delivery,omitempty"`
	Decision                 string                                  `json:"decision,omitempty"`
}

func newConversationDelegationPayload(value sdk.ConversationDelegation) conversationDelegationPayload {
	return conversationDelegationPayload{
		SubjectExited: value.SubjectExited, ParticipantsRevision: value.ParticipantsRevision, Participants: value.Participants,
		ExecutionSubject: value.ExecutionSubject, Disagreements: value.Disagreements, DisagreementsOmitted: value.DisagreementsOmitted,
		Verification: value.Verification, AssignmentNumber: value.AssignmentNumber, Handoff: value.Handoff,
		StructuredInput: value.StructuredInput, InputSource: value.InputSource, Dependencies: value.Dependencies,
		PendingChanges: value.PendingChanges, AgreementRevision: value.AgreementRevision,
		AdoptedAgreementRevision: value.AdoptedAgreementRevision, AdoptedAt: value.AdoptedAt, BriefSource: value.BriefSource,
		Requirements: value.Requirements, WorkBudget: value.WorkBudget, WorkUsage: value.WorkUsage, SourceAgent: value.SourceAgent,
		Model: value.Model, ModelExplicit: value.ModelExplicit, FromAgentID: value.FromAgentID, ToAgentID: value.ToAgentID,
		SourceRunID: value.SourceRunID, TaskID: value.TaskID, Purpose: value.Purpose, Brief: value.Brief, Input: value.Input,
		Budget: value.Budget, OutputSchema: value.OutputSchema, Delivery: value.Delivery, Decision: value.Decision,
	}
}

func conversationDelegationPayloadParam(value sdk.ConversationDelegation) any {
	return conversationJSONParam(newConversationDelegationPayload(value))
}

type conversationDelegationProjection struct {
	id, ownerUserID, scopeKey, conversationID string
	sourceConversationID, rootConversationID  string
	status                                    string
	revision, createdAt, updatedAt            int64
	payload                                   []byte
}

func (projection *conversationDelegationProjection) scanDestinations() []any {
	return []any{
		&projection.id, &projection.ownerUserID, &projection.scopeKey, &projection.conversationID,
		&projection.sourceConversationID, &projection.rootConversationID, &projection.status, &projection.revision,
		&projection.createdAt, &projection.updatedAt, &projection.payload,
	}
}

func (projection conversationDelegationProjection) delegation() (sdk.ConversationDelegation, error) {
	var payload conversationDelegationPayload
	if err := unmarshalDurableJSON(projection.payload, &payload); err != nil {
		return sdk.ConversationDelegation{}, fmt.Errorf("decode Conversation Delegation cold payload %q: %w", projection.id, err)
	}
	if projection.id == "" || projection.ownerUserID == "" || projection.scopeKey == "" || projection.scopeKey != projection.conversationID ||
		projection.conversationID == "" || projection.sourceConversationID == "" || projection.rootConversationID == "" ||
		projection.status == "" || projection.revision < 1 || projection.createdAt <= 0 || projection.updatedAt < projection.createdAt {
		return sdk.ConversationDelegation{}, conversationError("conflict", "delegation_projection_drift")
	}
	value := sdk.ConversationDelegation{
		SubjectExited: payload.SubjectExited, OwnerUserID: projection.ownerUserID,
		ParticipantsRevision: payload.ParticipantsRevision, Participants: payload.Participants, ExecutionSubject: payload.ExecutionSubject,
		Disagreements: payload.Disagreements, DisagreementsOmitted: payload.DisagreementsOmitted, Verification: payload.Verification,
		AssignmentNumber: payload.AssignmentNumber, Handoff: payload.Handoff, StructuredInput: payload.StructuredInput,
		InputSource: payload.InputSource, Dependencies: payload.Dependencies, PendingChanges: payload.PendingChanges,
		AgreementRevision: payload.AgreementRevision, AdoptedAgreementRevision: payload.AdoptedAgreementRevision,
		AdoptedAt: payload.AdoptedAt, BriefSource: payload.BriefSource, Requirements: payload.Requirements,
		WorkBudget: payload.WorkBudget, WorkUsage: payload.WorkUsage, RootConversationID: projection.rootConversationID,
		SourceAgent: payload.SourceAgent, Model: payload.Model, ModelExplicit: payload.ModelExplicit,
		ID: projection.id, FromAgentID: payload.FromAgentID, ToAgentID: payload.ToAgentID,
		SourceConversationID: projection.sourceConversationID, SourceRunID: payload.SourceRunID,
		ConversationID: projection.conversationID, TaskID: payload.TaskID, Purpose: payload.Purpose, Brief: payload.Brief,
		Input: payload.Input, Budget: payload.Budget, OutputSchema: payload.OutputSchema, Status: projection.status,
		Revision: projection.revision, Delivery: payload.Delivery, Decision: payload.Decision,
		CreatedAt: time.UnixMilli(projection.createdAt).UTC(), UpdatedAt: time.UnixMilli(projection.updatedAt).UTC(),
	}
	normalizeAgreement(&value)
	return value, nil
}

func scanConversationDelegation(row rowScanner) (sdk.ConversationDelegation, error) {
	var projection conversationDelegationProjection
	if err := row.Scan(projection.scanDestinations()...); err != nil {
		return sdk.ConversationDelegation{}, err
	}
	return projection.delegation()
}
