package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

const conversationImprovementCandidatePayloadVersion = 1

const conversationCapabilityFeedbackPayloadVersion = 1

// conversationCapabilityFeedbackPayload contains only the cold descriptive
// body. Identity and source lineage are physical columns because source
// revocation validates them without decoding this JSON.
type conversationCapabilityFeedbackPayload struct {
	PayloadVersion  uint32            `json:"payload_version"`
	Outcome         string            `json:"outcome"`
	Reason          string            `json:"reason"`
	Uncertainty     string            `json:"uncertainty,omitempty"`
	AgentID         string            `json:"agent_id"`
	AgentRevision   int64             `json:"agent_revision"`
	AgentPrompt     string            `json:"agent_prompt_version"`
	TargetSkillKeys []string          `json:"target_skill_keys,omitempty"`
	SkillVersions   map[string]string `json:"skill_versions,omitempty"`
}

func conversationCapabilityFeedbackPayloadOf(item agentsdk.ConversationCapabilityFeedback) conversationCapabilityFeedbackPayload {
	return conversationCapabilityFeedbackPayload{
		PayloadVersion: conversationCapabilityFeedbackPayloadVersion,
		Outcome:        item.Outcome, Reason: item.Reason, Uncertainty: item.Uncertainty,
		AgentID: item.AgentID, AgentRevision: item.AgentRevision, AgentPrompt: item.AgentPromptVersion,
		TargetSkillKeys: append([]string(nil), item.TargetSkillKeys...), SkillVersions: cloneConversationStringMap(item.SkillVersions),
	}
}

func scanConversationCapabilityFeedback(scanner conversationImprovementCandidateScanner, leading ...any) (agentsdk.ConversationCapabilityFeedback, error) {
	var item agentsdk.ConversationCapabilityFeedback
	var createdAt int64
	var raw []byte
	destinations := append(leading, &item.ID, &item.TaskID, &item.RunID, &item.ArtifactID, &item.ArtifactVersion, &createdAt, &raw)
	if err := scanner.Scan(destinations...); err != nil {
		return item, err
	}
	var payload conversationCapabilityFeedbackPayload
	if err := unmarshalDurableJSON(raw, &payload); err != nil {
		return item, fmt.Errorf("decode Conversation Capability feedback payload: %w", err)
	}
	if payload.PayloadVersion != conversationCapabilityFeedbackPayloadVersion {
		return item, fmt.Errorf("Conversation Capability feedback payload version %d is invalid", payload.PayloadVersion)
	}
	item.Outcome, item.Reason, item.Uncertainty = payload.Outcome, payload.Reason, payload.Uncertainty
	item.AgentID, item.AgentRevision, item.AgentPromptVersion = payload.AgentID, payload.AgentRevision, payload.AgentPrompt
	item.TargetSkillKeys, item.SkillVersions = append([]string(nil), payload.TargetSkillKeys...), cloneConversationStringMap(payload.SkillVersions)
	item.CreatedAt = time.UnixMilli(createdAt).UTC()
	return item, nil
}

func cloneConversationStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

// conversationImprovementCandidatePayload stores only cold values that are
// always loaded as one immutable object. Identity, lifecycle, CAS and ordering
// facts live exclusively in typed table columns and are reconstructed by the
// scanner below; they are intentionally not duplicated in this JSON.
type conversationImprovementCandidatePayload struct {
	PayloadVersion   uint32                                      `json:"payload_version"`
	BaselineVersion  string                                      `json:"baseline_version,omitempty"`
	BaselineProposal json.RawMessage                             `json:"baseline_proposal,omitempty"`
	BaselineSnapshot bool                                        `json:"baseline_snapshot,omitempty"`
	FeedbackIDs      []string                                    `json:"feedback_ids"`
	Proposal         json.RawMessage                             `json:"proposal"`
	Reason           string                                      `json:"reason"`
	Evaluation       *agentsdk.ConversationImprovementEvaluation `json:"evaluation,omitempty"`
}

type conversationImprovementCandidateScanner interface {
	Scan(...any) error
}

func conversationImprovementCandidateColumns() []string {
	return []string{"candidate_id", "kind", "target_key", "version", "status", "revision", "created_at", "updated_at", "payload_json"}
}

func conversationImprovementCandidatePayloadOf(item agentsdk.ConversationImprovementCandidate) conversationImprovementCandidatePayload {
	return conversationImprovementCandidatePayload{
		PayloadVersion:  conversationImprovementCandidatePayloadVersion,
		BaselineVersion: item.BaselineVersion, BaselineProposal: append(json.RawMessage(nil), item.BaselineProposal...),
		BaselineSnapshot: item.BaselineSnapshot, FeedbackIDs: append([]string(nil), item.FeedbackIDs...),
		Proposal: append(json.RawMessage(nil), item.Proposal...), Reason: item.Reason, Evaluation: item.Evaluation,
	}
}

func scanConversationImprovementCandidate(scanner conversationImprovementCandidateScanner, leading ...any) (agentsdk.ConversationImprovementCandidate, error) {
	var item agentsdk.ConversationImprovementCandidate
	var createdAt, updatedAt int64
	var raw []byte
	destinations := append(leading,
		&item.ID, &item.Kind, &item.TargetKey, &item.Version, &item.Status, &item.Revision,
		&createdAt, &updatedAt, &raw,
	)
	if err := scanner.Scan(destinations...); err != nil {
		return item, err
	}
	var payload conversationImprovementCandidatePayload
	if err := unmarshalDurableJSON(raw, &payload); err != nil {
		return item, fmt.Errorf("decode Conversation Improvement candidate payload: %w", err)
	}
	if payload.PayloadVersion != conversationImprovementCandidatePayloadVersion {
		return item, fmt.Errorf("Conversation Improvement candidate payload version %d is invalid", payload.PayloadVersion)
	}
	item.BaselineVersion = payload.BaselineVersion
	item.BaselineProposal = append(json.RawMessage(nil), payload.BaselineProposal...)
	item.BaselineSnapshot = payload.BaselineSnapshot
	item.FeedbackIDs = append([]string(nil), payload.FeedbackIDs...)
	item.Proposal = append(json.RawMessage(nil), payload.Proposal...)
	item.Reason = payload.Reason
	item.Evaluation = payload.Evaluation
	item.CreatedAt = time.UnixMilli(createdAt).UTC()
	item.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return item, nil
}

func (s *ConversationStore) PublishedConversationSkills(ctx context.Context, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationSkillVersion, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationCapabilityConfigTable).Columns("version", "candidate_id", "revision", "payload_json", "updated_at").Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", "skill"))).OrderBy(query.Ascending("target_key")).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := []agentsdk.ConversationSkillVersion{}
	for rows.Next() {
		var version, candidateID string
		var revision, updated int64
		var raw []byte
		if err := rows.Scan(&version, &candidateID, &revision, &raw, &updated); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		var definition agentsdk.SkillSchema
		if err := unmarshalDurableJSON(raw, &definition); err != nil {
			return nil, errorsJoinClose(errors.Join(conversationError("unavailable", "skill_configuration_invalid"), fmt.Errorf("decode published Conversation Skill %q: %w", version, err)), rows)
		}
		if definition.Version != version {
			return nil, errorsJoinClose(conversationError("unavailable", "skill_configuration_invalid"), rows)
		}
		digest, err := conversationValueHash(definition)
		if err != nil {
			return nil, errorsJoinClose(fmt.Errorf("hash published Conversation Skill %q: %w", version, err), rows)
		}
		published := time.UnixMilli(updated).UTC()
		out = append(out, agentsdk.ConversationSkillVersion{Definition: definition, Digest: digest, State: "published", Revision: revision, EvaluationID: "evaluation_" + candidateID, CreatedAt: published, PublishedAt: &published})
	}
	return out, errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) ConversationCapabilityConfiguration(ctx context.Context, kind, target string, a agentsdk.ConversationAuthority) (agentsdk.ConversationCapabilityConfiguration, bool, error) {
	var out agentsdk.ConversationCapabilityConfiguration
	if err := conversationAuthority(a); err != nil {
		return out, false, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationCapabilityConfigTable).Columns("version", "candidate_id", "revision", "payload_json", "updated_at").Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", kind), query.Equal("target_key", target))).Build()
	if err != nil {
		return out, false, err
	}
	var updated int64
	err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&out.Version, &out.CandidateID, &out.Revision, &out.Payload, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	out.Kind, out.TargetKey, out.UpdatedAt = kind, target, time.UnixMilli(updated).UTC()
	return out, true, nil
}

func (s *ConversationStore) ConversationSkillVersion(ctx context.Context, key, version string, a agentsdk.ConversationAuthority) (agentsdk.ConversationSkillVersion, error) {
	var out agentsdk.ConversationSkillVersion
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns(conversationImprovementCandidateColumns()...).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", "skill"), query.Equal("target_key", key), query.Equal("version", version))).Build()
	if err != nil {
		return out, err
	}
	candidate, err := scanConversationImprovementCandidate(s.store.Database().QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return out, conversationError("not_found", "skill_not_found")
	}
	if err != nil {
		return out, errors.Join(conversationError("unavailable", "skill_configuration_invalid"), fmt.Errorf("decode Conversation Skill candidate %q at version %q: %w", key, version, err))
	}
	if err := unmarshalDurableJSON(candidate.Proposal, &out.Definition); err != nil {
		return out, errors.Join(conversationError("unavailable", "skill_configuration_invalid"), fmt.Errorf("decode Conversation Skill proposal %q at version %q: %w", key, version, err))
	}
	digest, err := conversationValueHash(out.Definition)
	if err != nil {
		return out, fmt.Errorf("hash Conversation Skill %q at version %q: %w", key, version, err)
	}
	out.Digest, out.State, out.Revision = digest, candidate.Status, candidate.Revision
	out.CreatedAt = candidate.CreatedAt
	if candidate.Status == "published" {
		published := candidate.UpdatedAt
		out.PublishedAt = &published
	}
	if candidate.Evaluation != nil {
		out.EvaluationID = candidate.Evaluation.ID
	}
	return out, nil
}

func (s *ConversationStore) CreateConversationCapabilityFeedback(ctx context.Context, clientID string, prepared agentsdk.ConversationCapabilityFeedback, request agentsdk.ConversationCapabilityFeedbackCreate, a agentsdk.ConversationAuthority) (agentsdk.ConversationCapabilityFeedback, error) {
	var out agentsdk.ConversationCapabilityFeedback
	requestHash, err := conversationValueHash(request)
	if err != nil {
		return out, fmt.Errorf("hash Conversation Capability feedback request: %w", err)
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(a); err != nil {
			return err
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationCapabilityFeedbackTable).
			Columns("request_hash", "feedback_id", "task_id", "run_id", "artifact_id", "artifact_version", "created_at", "payload_json").
			Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("client_id", clientID))).Build()
		if err != nil {
			return err
		}
		var hash string
		var replayed agentsdk.ConversationCapabilityFeedback
		replayed, err = scanConversationCapabilityFeedback(tx.QueryRowContext(ctx, q, args...), &hash)
		if err == nil {
			if hash != requestHash {
				return conversationError("conflict", "idempotency_conflict")
			}
			out = replayed
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out = prepared
		q, args, err = query.NewInsertBuilder(s.store.Renderer(), conversationCapabilityFeedbackTable).
			Columns("owner_key", "feedback_id", "client_id", "request_hash", "task_id", "run_id", "artifact_id", "artifact_version", "payload_json", "created_at").
			Values(conversationOwner(a), out.ID, clientID, requestHash, out.TaskID, out.RunID, out.ArtifactID, out.ArtifactVersion, conversationJSONParam(conversationCapabilityFeedbackPayloadOf(out)), out.CreatedAt.UnixMilli()).Build()
		return conversationExec(ctx, tx, q, args, err)
	})
	return out, err
}

func (s *ConversationStore) ConversationCapabilityFeedbacks(ctx context.Context, ids []string, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationCapabilityFeedback, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []agentsdk.ConversationCapabilityFeedback{}, nil
	}
	if len(ids) > 64 {
		return nil, conversationError("bad_request", "feedback_query_invalid")
	}
	values := make([]any, len(ids))
	positions := make(map[string]int, len(ids))
	for index, id := range ids {
		if !personalMemoryKey(id) {
			return nil, conversationError("bad_request", "feedback_query_invalid")
		}
		if _, duplicate := positions[id]; duplicate {
			return nil, conversationError("bad_request", "feedback_query_invalid")
		}
		positions[id], values[index] = index, id
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationCapabilityFeedbackTable).
		Columns("feedback_id", "task_id", "run_id", "artifact_id", "artifact_version", "created_at", "payload_json").
		Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.In("feedback_id", values...))).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Capability feedback batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Capability feedback batch: %w", err)
	}
	out := make([]agentsdk.ConversationCapabilityFeedback, len(ids))
	found := make([]bool, len(ids))
	for rows.Next() {
		item, scanErr := scanConversationCapabilityFeedback(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation Capability feedback batch: %w", scanErr), rows)
		}
		id := item.ID
		index, expected := positions[id]
		if !expected || found[index] {
			return nil, errorsJoinClose(conversationError("unavailable", "feedback_projection_invalid"), rows)
		}
		out[index] = item
		found[index] = true
	}
	if err = rows.Err(); err != nil {
		return nil, errorsJoinClose(fmt.Errorf("iterate Conversation Capability feedback batch: %w", err), rows)
	}
	if err = rows.Close(); err != nil {
		return nil, fmt.Errorf("close Conversation Capability feedback batch: %w", err)
	}
	for _, exists := range found {
		if !exists {
			return nil, conversationError("not_found", "feedback_not_found")
		}
	}
	return out, nil
}

func (s *ConversationStore) CreateConversationImprovementCandidate(ctx context.Context, clientID string, prepared agentsdk.ConversationImprovementCandidate, request agentsdk.ConversationImprovementCandidateCreate, a agentsdk.ConversationAuthority) (agentsdk.ConversationImprovementCandidate, error) {
	var out agentsdk.ConversationImprovementCandidate
	requestHash, err := conversationValueHash(request)
	if err != nil {
		return out, fmt.Errorf("hash Conversation Improvement candidate request: %w", err)
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(a); err != nil {
			return err
		}
		columns := append([]string{"request_hash"}, conversationImprovementCandidateColumns()...)
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns(columns...).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("client_id", clientID))).Build()
		if err != nil {
			return err
		}
		var hash string
		out, err = scanConversationImprovementCandidate(tx.QueryRowContext(ctx, q, args...), &hash)
		if err == nil {
			if hash != requestHash {
				return conversationError("conflict", "idempotency_conflict")
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out = prepared
		q, args, err = query.NewInsertBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns("owner_key", "candidate_id", "client_id", "kind", "target_key", "version", "status", "revision", "request_hash", "payload_json", "created_at", "updated_at").Values(conversationOwner(a), out.ID, clientID, out.Kind, out.TargetKey, out.Version, out.Status, out.Revision, requestHash, conversationJSONParam(conversationImprovementCandidatePayloadOf(out)), out.CreatedAt.UnixMilli(), out.UpdatedAt.UnixMilli()).Build()
		return conversationExec(ctx, tx, q, args, err)
	})
	return out, err
}

func (s *ConversationStore) conversationImprovementCandidate(ctx context.Context, db conversationDB, id string, a agentsdk.ConversationAuthority) (agentsdk.ConversationImprovementCandidate, error) {
	var out agentsdk.ConversationImprovementCandidate
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns(conversationImprovementCandidateColumns()...).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("candidate_id", id))).Build()
	if err != nil {
		return out, err
	}
	out, err = scanConversationImprovementCandidate(db.QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return out, conversationError("not_found", "improvement_candidate_not_found")
	}
	if err != nil {
		return out, err
	}
	return out, nil
}

func (s *ConversationStore) ConversationImprovementCandidate(ctx context.Context, id string, a agentsdk.ConversationAuthority) (agentsdk.ConversationImprovementCandidate, error) {
	if err := conversationAuthority(a); err != nil {
		return agentsdk.ConversationImprovementCandidate{}, err
	}
	return s.conversationImprovementCandidate(ctx, s.store.Database(), id, a)
}

func (s *ConversationStore) ConversationImprovementCandidates(ctx context.Context, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationImprovementCandidate, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns(conversationImprovementCandidateColumns()...).Where(query.Equal("owner_key", conversationOwner(a))).OrderBy(query.Descending("updated_at")).Limit(100).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := []agentsdk.ConversationImprovementCandidate{}
	for rows.Next() {
		item, scanErr := scanConversationImprovementCandidate(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		out = append(out, item)
	}
	return out, errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) updateImprovementCandidate(ctx context.Context, tx *sql.Tx, item agentsdk.ConversationImprovementCandidate, expected int64, a agentsdk.ConversationAuthority) error {
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Set("status", item.Status).Set("revision", item.Revision).Set("payload_json", conversationJSONParam(conversationImprovementCandidatePayloadOf(item))).Set("updated_at", item.UpdatedAt.UnixMilli()).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("candidate_id", item.ID), query.Equal("revision", expected))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

func (s *ConversationStore) ensureImprovementBaselineSnapshot(ctx context.Context, tx *sql.Tx, current agentsdk.ConversationImprovementCandidate, now time.Time, a agentsdk.ConversationAuthority) error {
	if current.BaselineVersion == "" || len(current.BaselineProposal) == 0 || !json.Valid(current.BaselineProposal) || current.Evaluation == nil || !current.Evaluation.Passed {
		return conversationError("conflict", "improvement_baseline_snapshot_invalid")
	}
	baselineProposalHash, err := conversationValueHash(current.BaselineProposal)
	if err != nil {
		return fmt.Errorf("hash Conversation Improvement baseline proposal: %w", err)
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns(conversationImprovementCandidateColumns()...).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", current.Kind), query.Equal("target_key", current.TargetKey), query.Equal("version", current.BaselineVersion))).Build()
	if err != nil {
		return err
	}
	existing, err := scanConversationImprovementCandidate(tx.QueryRowContext(ctx, q, args...))
	if err == nil {
		existingProposalHash, err := conversationValueHash(existing.Proposal)
		if err != nil {
			return errors.Join(conversationError("unavailable", "improvement_candidate_invalid"), fmt.Errorf("hash stored Conversation Improvement baseline proposal: %w", err))
		}
		if existing.ID == current.ID || existingProposalHash != baselineProposalHash || existing.Evaluation == nil || !existing.Evaluation.Passed {
			return conversationError("conflict", "improvement_baseline_changed")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	id := "baseline_" + conversationStringsHash(current.Kind, current.TargetKey, current.BaselineVersion, baselineProposalHash)[:32]
	snapshot := agentsdk.ConversationImprovementCandidate{
		ID: id, Kind: current.Kind, TargetKey: current.TargetKey, Version: current.BaselineVersion,
		BaselineSnapshot: true, Proposal: append(json.RawMessage(nil), current.BaselineProposal...),
		FeedbackIDs: []string{}, Reason: "Configuration baseline archived before publishing " + current.ID,
		Status: "retired", Evaluation: current.Evaluation, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	snapshotHash, err := conversationValueHash(snapshot)
	if err != nil {
		return fmt.Errorf("hash Conversation Improvement baseline snapshot: %w", err)
	}
	q, args, err = query.NewInsertBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns("owner_key", "candidate_id", "client_id", "kind", "target_key", "version", "status", "revision", "request_hash", "payload_json", "created_at", "updated_at").Values(conversationOwner(a), snapshot.ID, "system_"+snapshot.ID, snapshot.Kind, snapshot.TargetKey, snapshot.Version, snapshot.Status, snapshot.Revision, snapshotHash, conversationJSONParam(conversationImprovementCandidatePayloadOf(snapshot)), snapshot.CreatedAt.UnixMilli(), snapshot.UpdatedAt.UnixMilli()).Build()
	return conversationExec(ctx, tx, q, args, err)
}

func (s *ConversationStore) EvaluateConversationImprovementCandidate(ctx context.Context, id string, in agentsdk.ConversationImprovementEvaluationWrite, a agentsdk.ConversationAuthority) (agentsdk.ConversationImprovementCandidate, error) {
	var out agentsdk.ConversationImprovementCandidate
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		key := conversationStringsHash("improvement_evaluate", id, in.ClientID)
		if replay, err := s.collaborationReplay(ctx, tx, a, key, in, &out); err != nil || replay {
			return err
		}
		current, err := s.conversationImprovementCandidate(ctx, tx, id, a)
		if err != nil {
			return err
		}
		if current.Revision != in.ExpectedRevision || current.Status != "candidate" {
			return conversationError("conflict", "improvement_revision_conflict")
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		current.Evaluation = &agentsdk.ConversationImprovementEvaluation{ID: "evaluation_" + current.ID, SuiteVersion: in.SuiteVersion, ScenarioIDs: append([]string(nil), in.ScenarioIDs...), BaselineCompleted: in.BaselineCompleted, CandidateCompleted: in.CandidateCompleted, BaselineOmissions: in.BaselineOmissions, CandidateOmissions: in.CandidateOmissions, Regressions: append([]string(nil), in.Regressions...), Passed: in.Passed, Notes: in.Notes, CreatedAt: now}
		current.Status, current.Revision, current.UpdatedAt = "evaluated", current.Revision+1, now
		if err := s.updateImprovementCandidate(ctx, tx, current, in.ExpectedRevision, a); err != nil {
			return err
		}
		out = current
		return s.saveCollaborationMutation(ctx, tx, a, key, in, out)
	})
	return out, err
}

func (s *ConversationStore) PublishConversationImprovementCandidate(ctx context.Context, id string, in agentsdk.ConversationImprovementPublish, a agentsdk.ConversationAuthority) (agentsdk.ConversationImprovementCandidate, error) {
	var out agentsdk.ConversationImprovementCandidate
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		key := conversationStringsHash("improvement_publish", id, in.ClientID)
		if replay, err := s.collaborationReplay(ctx, tx, a, key, in, &out); err != nil || replay {
			return err
		}
		current, err := s.conversationImprovementCandidate(ctx, tx, id, a)
		if err != nil {
			return err
		}
		if current.Revision != in.ExpectedRevision || current.Status != "evaluated" || current.Evaluation == nil || !current.Evaluation.Passed || len(current.Evaluation.Regressions) > 0 {
			return conversationError("conflict", "improvement_evaluation_required")
		}
		var existingRevision int64
		var previousCandidateID, previousVersion string
		var previousPayload []byte
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationCapabilityConfigTable).Columns("revision", "candidate_id", "version", "payload_json").Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", current.Kind), query.Equal("target_key", current.TargetKey))).Build()
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, q, args...).Scan(&existingRevision, &previousCandidateID, &previousVersion, &previousPayload)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if previousCandidateID != "" {
			previousPayloadHash, hashErr := conversationValueHash(json.RawMessage(previousPayload))
			if hashErr != nil {
				return errors.Join(conversationError("unavailable", "skill_configuration_invalid"), fmt.Errorf("hash stored Conversation Capability configuration: %w", hashErr))
			}
			baselineProposalHash, hashErr := conversationValueHash(current.BaselineProposal)
			if hashErr != nil {
				return errors.Join(conversationError("unavailable", "improvement_candidate_invalid"), fmt.Errorf("hash Conversation Improvement baseline proposal: %w", hashErr))
			}
			if previousVersion != current.BaselineVersion || previousPayloadHash != baselineProposalHash {
				return conversationError("conflict", "improvement_baseline_changed")
			}
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		if err := s.ensureImprovementBaselineSnapshot(ctx, tx, current, now, a); err != nil {
			return err
		}
		if previousCandidateID != "" && previousCandidateID != current.ID {
			previous, previousErr := s.conversationImprovementCandidate(ctx, tx, previousCandidateID, a)
			if previousErr != nil {
				return previousErr
			}
			if previous.Status == "published" {
				previous.Status, previous.Revision, previous.UpdatedAt = "retired", previous.Revision+1, now
				if err := s.updateImprovementCandidate(ctx, tx, previous, previous.Revision-1, a); err != nil {
					return err
				}
			}
		}
		columns := []string{"owner_key", "kind", "target_key", "version", "candidate_id", "revision", "payload_json", "updated_at"}
		insert := query.NewInsertBuilder(s.store.Renderer(), conversationCapabilityConfigTable).Columns(columns...).Values(conversationOwner(a), current.Kind, current.TargetKey, current.Version, current.ID, existingRevision+1, current.Proposal, now.UnixMilli())
		insert, err = s.store.Profile().ApplyUpsert(insert, []string{"owner_key", "kind", "target_key"}, query.AssignExpression("version", query.InsertedValue("version")), query.AssignExpression("candidate_id", query.InsertedValue("candidate_id")), query.AssignExpression("revision", query.InsertedValue("revision")), query.AssignExpression("payload_json", query.InsertedValue("payload_json")), query.AssignExpression("updated_at", query.InsertedValue("updated_at")))
		if err != nil {
			return err
		}
		q, args, err = insert.Build()
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return err
		}
		current.Status, current.Revision, current.UpdatedAt = "published", current.Revision+1, now
		if err := s.updateImprovementCandidate(ctx, tx, current, in.ExpectedRevision, a); err != nil {
			return err
		}
		out = current
		return s.saveCollaborationMutation(ctx, tx, a, key, in, out)
	})
	return out, err
}

func (s *ConversationStore) RollbackConversationImprovement(ctx context.Context, id string, in agentsdk.ConversationImprovementRollback, a agentsdk.ConversationAuthority) (agentsdk.ConversationImprovementCandidate, error) {
	var out agentsdk.ConversationImprovementCandidate
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		key := conversationStringsHash("improvement_rollback", id, in.ClientID)
		if replay, err := s.collaborationReplay(ctx, tx, a, key, in, &out); err != nil || replay {
			return err
		}
		current, err := s.conversationImprovementCandidate(ctx, tx, id, a)
		if err != nil {
			return err
		}
		if current.Revision != in.ExpectedRevision || current.Status != "published" || current.Version == in.TargetVersion {
			return conversationError("conflict", "improvement_revision_conflict")
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationImprovementCandidateTable).Columns(conversationImprovementCandidateColumns()...).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", current.Kind), query.Equal("target_key", current.TargetKey), query.Equal("version", in.TargetVersion))).Build()
		if err != nil {
			return err
		}
		target, scanErr := scanConversationImprovementCandidate(tx.QueryRowContext(ctx, q, args...))
		if errors.Is(scanErr, sql.ErrNoRows) {
			return conversationError("not_found", "improvement_version_not_found")
		} else if scanErr != nil {
			return errors.Join(conversationError("unavailable", "improvement_candidate_invalid"), fmt.Errorf("decode Conversation Improvement rollback target %q: %w", in.TargetVersion, scanErr))
		}
		if target.Evaluation == nil || !target.Evaluation.Passed {
			return conversationError("conflict", "improvement_evaluation_required")
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		var configRevision int64
		q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationCapabilityConfigTable).Columns("revision").Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", current.Kind), query.Equal("target_key", current.TargetKey), query.Equal("candidate_id", current.ID))).Build()
		if err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, q, args...).Scan(&configRevision); errors.Is(err, sql.ErrNoRows) {
			return conversationError("conflict", "improvement_revision_conflict")
		} else if err != nil {
			return err
		}
		q, args, err = query.NewUpdateBuilder(s.store.Renderer(), conversationCapabilityConfigTable).Set("version", target.Version).Set("candidate_id", target.ID).Set("revision", configRevision+1).Set("payload_json", target.Proposal).Set("updated_at", now.UnixMilli()).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("kind", current.Kind), query.Equal("target_key", current.TargetKey), query.Equal("candidate_id", current.ID), query.Equal("revision", configRevision))).Build()
		if err = conversationCAS(ctx, tx, q, args, err); err != nil {
			return err
		}
		current.Status, current.Revision, current.UpdatedAt = "rolled_back", current.Revision+1, now
		if err := s.updateImprovementCandidate(ctx, tx, current, in.ExpectedRevision, a); err != nil {
			return err
		}
		target.Status, target.Revision, target.UpdatedAt = "published", target.Revision+1, now
		if err := s.updateImprovementCandidate(ctx, tx, target, target.Revision-1, a); err != nil {
			return err
		}
		out = target
		return s.saveCollaborationMutation(ctx, tx, a, key, in, out)
	})
	return out, err
}

var _ persistence.ConversationImprovementRepository = (*ConversationStore)(nil)
