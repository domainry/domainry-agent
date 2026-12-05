package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	"github.com/domainry/domainry-orm/query"
)

var (
	ErrReleaseAdmissionsStopped = errors.New("release admissions stopped")
	ErrReleaseEffectFrozen      = errors.New("release Effect frozen")
	ErrReleaseSnapshotInvalid   = errors.New("release snapshot invalidated")
	ErrReleaseQualityUnverified = errors.New("release quality is unverified or failed")
)

const releaseIncidentBatchLimit = 500

// ReleaseControlStore is the PostgreSQL-backed adapter for release activation
// and security-incident containment. Collections cross the database boundary
// as set operations; no batch method calls a single-item I/O method in a loop.
type ReleaseControlStore struct{ store *Store }

func NewReleaseControlStore(store *Store) (*ReleaseControlStore, error) {
	if store == nil || store.Database() == nil || store.Renderer() == nil {
		return nil, fmt.Errorf("Release control store is unavailable")
	}
	return &ReleaseControlStore{store: store}, nil
}

func (s *ReleaseControlStore) StopIncidentAdmissions(ctx context.Context, releaseDigest string) error {
	if err := s.validateRelease(ctx, releaseDigest); err != nil {
		return fmt.Errorf("stop incident admission: %w", err)
	}
	now := time.Now().UTC().UnixMilli()
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), agentReleaseControlTable).
		Columns("release_digest", "admissions_stopped", "active", "updated_at").
		Values(releaseDigest, true, false, now).
		OnConflictDoUpdate([]string{"release_digest"}, query.Assign("admissions_stopped", true), query.Assign("updated_at", now)).Build()
	if err != nil {
		return fmt.Errorf("build incident admission stop: %w", err)
	}
	if _, err = s.store.Database().ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("stop incident admission: %w", err)
	}
	return nil
}

func (s *ReleaseControlStore) ActivateRelease(ctx context.Context, releaseDigest string) (returnErr error) {
	if err := s.validateRelease(ctx, releaseDigest); err != nil {
		return fmt.Errorf("activate Release: %w", err)
	}
	if err := s.EnsureAdmissionsAllowed(ctx, releaseDigest); err != nil {
		return fmt.Errorf("activate Release admission gate: %w", err)
	}
	quality, found, err := NewReleaseManifestStore(s.store).ResolveQuality(ctx, releaseDigest)
	if err != nil {
		return fmt.Errorf("activate Release quality gate: %w", err)
	}
	if !found || !quality.Passed() {
		return fmt.Errorf("activate Release quality gate for %s: %w", releaseDigest, ErrReleaseQualityUnverified)
	}
	// Activation is rare control-plane work. Serializable isolation prevents
	// concurrent candidates from both observing no active row and committing a
	// split-brain active=true projection; serialization failures remain visible
	// to the caller for bounded retry.
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return fmt.Errorf("begin Release activation: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rollbackReleaseControl(tx)) }()
	deactivate, deactivateArgs, err := query.NewUpdateBuilder(s.store.Renderer(), agentReleaseControlTable).
		Set("active", false).Where(query.Equal("active", true)).Build()
	if err != nil {
		return fmt.Errorf("build active Release deactivation: %w", err)
	}
	if _, err = tx.ExecContext(ctx, deactivate, deactivateArgs...); err != nil {
		return fmt.Errorf("deactivate previous Release: %w", err)
	}
	now := time.Now().UTC().UnixMilli()
	activate, activateArgs, err := query.NewInsertBuilder(s.store.Renderer(), agentReleaseControlTable).
		Columns("release_digest", "admissions_stopped", "active", "updated_at").
		Values(releaseDigest, false, true, now).
		OnConflictDoUpdate([]string{"release_digest"}, query.Assign("active", true), query.Assign("updated_at", now)).Build()
	if err != nil {
		return fmt.Errorf("build Release activation: %w", err)
	}
	if _, err = tx.ExecContext(ctx, activate, activateArgs...); err != nil {
		return fmt.Errorf("activate Release row: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit Release activation: %w", err)
	}
	return nil
}

func (s *ReleaseControlStore) EnsureAdmissionsAllowed(ctx context.Context, releaseDigest string) error {
	if err := s.validateRelease(ctx, releaseDigest); err != nil {
		return fmt.Errorf("check Release admission: %w", err)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentReleaseControlTable).
		Columns("admissions_stopped").Where(query.Equal("release_digest", releaseDigest)).Limit(1).Build()
	if err != nil {
		return fmt.Errorf("build Release admission check: %w", err)
	}
	var stopped bool
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&stopped); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("query Release admission check: %w", err)
	}
	if stopped {
		return ErrReleaseAdmissionsStopped
	}
	return nil
}

func (s *ReleaseControlStore) FreezeEffectBatch(ctx context.Context, digests []string) error {
	return s.upsertIncidentItems(ctx, "effect", "frozen", digests)
}

func (s *ReleaseControlStore) InvalidateSnapshotBatch(ctx context.Context, digests []string) error {
	return s.upsertIncidentItems(ctx, "snapshot", "invalidated", digests)
}

func (s *ReleaseControlStore) RecordSnapshotLineageBatch(ctx context.Context, values []releasegovernance.SnapshotLineageEvidence) (returnErr error) {
	if s == nil || s.store == nil || ctx == nil || len(values) == 0 || len(values) > releaseIncidentBatchLimit {
		return fmt.Errorf("record snapshot lineage batch: invalid input")
	}
	seen := make(map[string]struct{}, len(values))
	now := time.Now().UTC().UnixMilli()
	insert := query.NewInsertBuilder(s.store.Renderer(), agentReleaseIncidentItemTable).
		Columns("item_kind", "item_digest", "action_state", "lineage_digest", "updated_at")
	for index, value := range values {
		if !value.Valid() {
			return fmt.Errorf("record snapshot lineage at index %d: invalid evidence", index)
		}
		if _, duplicate := seen[value.SnapshotDigest]; duplicate {
			return fmt.Errorf("record snapshot lineage at index %d: duplicate snapshot", index)
		}
		seen[value.SnapshotDigest] = struct{}{}
		insert.Values("snapshot", value.SnapshotDigest, "observed", value.LineageDigest, now)
	}
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin snapshot lineage batch: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rollbackReleaseControl(tx)) }()
	statement, args, err := insert.OnConflictDoNothing("item_kind", "item_digest").Build()
	if err != nil {
		return fmt.Errorf("build snapshot lineage batch insert: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("insert snapshot lineage batch: %w", err)
	}
	statement, args = buildSnapshotLineageUpdate(s.store, values, now)
	if statement == "" {
		return fmt.Errorf("build snapshot lineage batch update")
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("update snapshot lineage batch: %w", err)
	}
	if affected, affectedErr := result.RowsAffected(); affectedErr != nil || affected != int64(len(values)) {
		return errors.Join(fmt.Errorf("snapshot lineage batch updated %d of %d rows", affected, len(values)), affectedErr)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit snapshot lineage batch: %w", err)
	}
	return nil
}

func (s *ReleaseControlStore) PreserveSanitizedEvidence(ctx context.Context, evidence releasegovernance.IncidentEvidence) (digest string, returnErr error) {
	if s == nil || s.store == nil || ctx == nil || strings.TrimSpace(evidence.IncidentID) == "" || !harness.Digest(evidence.ReleaseDigest).Valid() || !harness.Digest(evidence.ObservationDigest).Valid() {
		return "", fmt.Errorf("preserve incident evidence: invalid input")
	}
	effects, err := canonicalReleaseDigests(evidence.EffectDigests)
	if err != nil {
		return "", fmt.Errorf("preserve incident Effect evidence: %w", err)
	}
	snapshots, err := canonicalReleaseDigests(evidence.SnapshotDigests)
	if err != nil {
		return "", fmt.Errorf("preserve incident snapshot evidence: %w", err)
	}
	evidence.EffectDigests, evidence.SnapshotDigests = effects, snapshots
	raw, err := json.Marshal(evidence)
	if err != nil {
		return "", fmt.Errorf("encode incident evidence: %w", err)
	}
	digest = string(harness.NewDigest(raw))
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return "", fmt.Errorf("begin incident evidence preservation: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rollbackReleaseControl(tx)) }()
	now := time.Now().UTC().UnixMilli()
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), agentReleaseIncidentTable).
		Columns("incident_id", "release_digest", "observation_digest", "evidence_digest", "contained", "created_at", "updated_at").
		Values(evidence.IncidentID, evidence.ReleaseDigest, evidence.ObservationDigest, digest, false, now, now).
		OnConflictDoNothing("incident_id").Build()
	if err != nil {
		return "", fmt.Errorf("build incident evidence insert: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return "", fmt.Errorf("insert incident evidence: %w", err)
	}
	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), agentReleaseIncidentTable).
		Columns("release_digest", "observation_digest", "evidence_digest").Where(query.Equal("incident_id", evidence.IncidentID)).ForUpdate().Build()
	if err != nil {
		return "", fmt.Errorf("build incident evidence verification: %w", err)
	}
	var storedRelease, storedObservation, storedEvidence string
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&storedRelease, &storedObservation, &storedEvidence); err != nil {
		return "", fmt.Errorf("verify incident evidence: %w", err)
	}
	if storedRelease != evidence.ReleaseDigest || storedObservation != evidence.ObservationDigest || storedEvidence != digest {
		return "", fmt.Errorf("incident evidence identity conflicts with immutable record")
	}
	if err = bindIncidentItems(ctx, tx, s.store, evidence.IncidentID, "effect", "frozen", effects); err != nil {
		return "", err
	}
	if err = bindIncidentItems(ctx, tx, s.store, evidence.IncidentID, "snapshot", "invalidated", snapshots); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", fmt.Errorf("commit incident evidence preservation: %w", err)
	}
	return digest, nil
}

func (s *ReleaseControlStore) LocateLineageBatch(ctx context.Context, digests []string) (returnDigest string, returnErr error) {
	values, err := canonicalReleaseDigests(digests)
	if s == nil || s.store == nil || ctx == nil || err != nil {
		return "", errors.Join(fmt.Errorf("locate incident lineage: invalid input"), err)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentReleaseIncidentItemTable).
		Columns("item_digest", "lineage_digest", "action_state").
		Where(query.And(query.Equal("item_kind", "snapshot"), query.In("item_digest", stringsToAny(values)...))).Build()
	if err != nil {
		return "", fmt.Errorf("build incident lineage lookup: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return "", fmt.Errorf("query incident lineage batch: %w", err)
	}
	lineageBySnapshot := make(map[string]string, len(values))
	for rows.Next() {
		var snapshot, lineage, state string
		if err = rows.Scan(&snapshot, &lineage, &state); err != nil {
			return "", errors.Join(fmt.Errorf("scan incident lineage batch: %w", err), rows.Close())
		}
		if state != "invalidated" || !harness.Digest(lineage).Valid() {
			return "", errors.Join(fmt.Errorf("incident snapshot %s has no invalidated lineage evidence", snapshot), rows.Close())
		}
		lineageBySnapshot[snapshot] = lineage
	}
	if err = rows.Err(); err != nil {
		return "", errors.Join(fmt.Errorf("iterate incident lineage batch: %w", err), rows.Close())
	}
	if err = rows.Close(); err != nil {
		return "", fmt.Errorf("close incident lineage batch: %w", err)
	}
	pairs := make([]releasegovernance.SnapshotLineageEvidence, len(values))
	for index, snapshot := range values {
		lineage := lineageBySnapshot[snapshot]
		if !harness.Digest(lineage).Valid() {
			return "", fmt.Errorf("incident snapshot %s is missing lineage evidence", snapshot)
		}
		pairs[index] = releasegovernance.SnapshotLineageEvidence{SnapshotDigest: snapshot, LineageDigest: lineage}
	}
	raw, err := json.Marshal(pairs)
	if err != nil {
		return "", fmt.Errorf("encode incident lineage bundle: %w", err)
	}
	return string(harness.NewDigest(raw)), nil
}

// RecordIncidentRegression persists evidence produced by the real corpus and
// Continuous Evaluation Gate. Storage never manufactures evaluation digests.
func (s *ReleaseControlStore) RecordIncidentRegression(ctx context.Context, promotion releasegovernance.IncidentPromotion, regression releasegovernance.IncidentRegressionResult) (returnErr error) {
	if s == nil || s.store == nil || ctx == nil || strings.TrimSpace(promotion.IncidentID) == "" ||
		!harness.Digest(promotion.ReleaseDigest).Valid() || !harness.Digest(promotion.EvidenceDigest).Valid() ||
		!harness.Digest(promotion.LineageDigest).Valid() || !harness.Digest(promotion.ReviewDigest).Valid() || !regression.Valid() {
		return fmt.Errorf("record incident regression: invalid input")
	}
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return fmt.Errorf("begin incident regression recording: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rollbackReleaseControl(tx)) }()
	now := time.Now().UTC().UnixMilli()
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), agentReleaseRegressionTable).
		Columns("corpus_digest", "gate_report_digest", "incident_id", "release_digest", "evidence_digest", "lineage_digest", "review_digest", "created_at").
		Values(regression.CorpusDigest, regression.GateReportDigest, promotion.IncidentID, promotion.ReleaseDigest, promotion.EvidenceDigest, promotion.LineageDigest, promotion.ReviewDigest, now).
		OnConflictDoNothing("incident_id").Build()
	if err != nil {
		return fmt.Errorf("build incident regression insert: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("insert incident regression: %w", err)
	}
	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), agentReleaseRegressionTable).
		Columns("release_digest", "evidence_digest", "lineage_digest", "review_digest", "corpus_digest", "gate_report_digest").
		Where(query.Equal("incident_id", promotion.IncidentID)).Limit(1).Build()
	if err != nil {
		return fmt.Errorf("build incident regression verification: %w", err)
	}
	var releaseDigest, evidenceDigest, lineageDigest, reviewDigest, corpusDigest, gateReportDigest string
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&releaseDigest, &evidenceDigest, &lineageDigest, &reviewDigest, &corpusDigest, &gateReportDigest); err != nil {
		return fmt.Errorf("verify incident regression: %w", err)
	}
	if releaseDigest != promotion.ReleaseDigest || evidenceDigest != promotion.EvidenceDigest || lineageDigest != promotion.LineageDigest ||
		reviewDigest != promotion.ReviewDigest || corpusDigest != regression.CorpusDigest || gateReportDigest != regression.GateReportDigest {
		return fmt.Errorf("incident regression %s conflicts with immutable evidence", promotion.IncidentID)
	}
	statement, args, err = query.NewUpdateBuilder(s.store.Renderer(), agentReleaseIncidentTable).
		Set("lineage_digest", promotion.LineageDigest).Set("review_digest", promotion.ReviewDigest).
		Set("corpus_digest", regression.CorpusDigest).Set("gate_report_digest", regression.GateReportDigest).
		Set("contained", true).Set("updated_at", now).
		Where(query.And(query.Equal("incident_id", promotion.IncidentID), query.Equal("release_digest", promotion.ReleaseDigest), query.Equal("evidence_digest", promotion.EvidenceDigest))).Build()
	if err != nil {
		return fmt.Errorf("build incident containment update: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("update incident containment: %w", err)
	}
	if affected, affectedErr := result.RowsAffected(); affectedErr != nil || affected != 1 {
		return errors.Join(fmt.Errorf("incident containment updated %d rows, want 1", affected), affectedErr)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit incident regression recording: %w", err)
	}
	return nil
}

// IncidentRegressionRecorder composes the evaluation and persistence ports.
// A gate failure is returned upstream and is never converted into a contained
// incident; a persistence failure preserves the valid evaluation result for
// logging while still failing containment.
type IncidentRegressionRecorder struct {
	evaluator releasegovernance.IncidentCorpusPort
	store     *ReleaseControlStore
}

func NewIncidentRegressionRecorder(evaluator releasegovernance.IncidentCorpusPort, store *ReleaseControlStore) (*IncidentRegressionRecorder, error) {
	if evaluator == nil || store == nil {
		return nil, fmt.Errorf("incident regression recorder dependencies are incomplete")
	}
	return &IncidentRegressionRecorder{evaluator: evaluator, store: store}, nil
}

func (recorder *IncidentRegressionRecorder) PromoteReviewedIncident(ctx context.Context, promotion releasegovernance.IncidentPromotion) (releasegovernance.IncidentRegressionResult, error) {
	if recorder == nil || recorder.evaluator == nil || recorder.store == nil {
		return releasegovernance.IncidentRegressionResult{}, fmt.Errorf("incident regression recorder is unavailable")
	}
	result, err := recorder.evaluator.PromoteReviewedIncident(ctx, promotion)
	if err != nil {
		return result, fmt.Errorf("evaluate reviewed incident regression: %w", err)
	}
	if !result.Valid() {
		return result, fmt.Errorf("evaluate reviewed incident regression: invalid corpus/gate evidence")
	}
	if err = recorder.store.RecordIncidentRegression(ctx, promotion, result); err != nil {
		return result, fmt.Errorf("persist reviewed incident regression: %w", err)
	}
	return result, nil
}

func (s *ReleaseControlStore) FrozenEffectBatch(ctx context.Context, digests []string) (map[string]bool, error) {
	return s.incidentItemStates(ctx, "effect", "frozen", digests)
}

func (s *ReleaseControlStore) InvalidatedSnapshotBatch(ctx context.Context, digests []string) (map[string]bool, error) {
	return s.incidentItemStates(ctx, "snapshot", "invalidated", digests)
}

func (s *ReleaseControlStore) EnsureEffectBatchAllowed(ctx context.Context, digests []string) error {
	frozen, err := s.FrozenEffectBatch(ctx, digests)
	if err != nil {
		return fmt.Errorf("check frozen Effect batch: %w", err)
	}
	if len(frozen) != 0 {
		return errors.Join(ErrReleaseEffectFrozen, fmt.Errorf("%d of %d Effects are frozen", len(frozen), len(digests)))
	}
	return nil
}

func (s *ReleaseControlStore) EnsureSnapshotBatchValid(ctx context.Context, digests []string) error {
	invalidated, err := s.InvalidatedSnapshotBatch(ctx, digests)
	if err != nil {
		return fmt.Errorf("check invalidated snapshot batch: %w", err)
	}
	if len(invalidated) != 0 {
		return errors.Join(ErrReleaseSnapshotInvalid, fmt.Errorf("%d of %d snapshots are invalidated", len(invalidated), len(digests)))
	}
	return nil
}

func (s *ReleaseControlStore) validateRelease(ctx context.Context, digest string) error {
	if s == nil || s.store == nil || ctx == nil || !harness.Digest(strings.TrimSpace(digest)).Valid() {
		return fmt.Errorf("Release control identity is invalid")
	}
	_, found, err := NewReleaseManifestStore(s.store).ResolveRelease(ctx, digest)
	if err != nil {
		return fmt.Errorf("resolve Release control manifest: %w", err)
	}
	if !found {
		return fmt.Errorf("Release control manifest is not registered")
	}
	return nil
}

func (s *ReleaseControlStore) upsertIncidentItems(ctx context.Context, kind, state string, digests []string) error {
	values, err := canonicalReleaseDigests(digests)
	if s == nil || s.store == nil || ctx == nil || err != nil {
		return errors.Join(fmt.Errorf("persist incident %s batch: invalid input", kind), err)
	}
	now := time.Now().UTC().UnixMilli()
	insert := query.NewInsertBuilder(s.store.Renderer(), agentReleaseIncidentItemTable).
		Columns("item_kind", "item_digest", "action_state", "updated_at")
	for _, digest := range values {
		insert.Values(kind, digest, state, now)
	}
	statement, args, err := insert.OnConflictDoUpdate(
		[]string{"item_kind", "item_digest"}, query.Assign("action_state", state), query.Assign("updated_at", now),
	).Build()
	if err != nil {
		return fmt.Errorf("build incident %s batch: %w", kind, err)
	}
	if _, err = s.store.Database().ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("persist incident %s batch: %w", kind, err)
	}
	return nil
}

func (s *ReleaseControlStore) incidentItemStates(ctx context.Context, kind, state string, digests []string) (map[string]bool, error) {
	values, err := canonicalReleaseDigests(digests)
	if s == nil || s.store == nil || ctx == nil || err != nil {
		return nil, errors.Join(fmt.Errorf("read incident %s batch: invalid input", kind), err)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentReleaseIncidentItemTable).
		Columns("item_digest").Where(query.And(
		query.Equal("item_kind", kind), query.Equal("action_state", state), query.In("item_digest", stringsToAny(values)...),
	)).Build()
	if err != nil {
		return nil, fmt.Errorf("build incident %s batch read: %w", kind, err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query incident %s batch: %w", kind, err)
	}
	out := make(map[string]bool, len(values))
	for rows.Next() {
		var digest string
		if err = rows.Scan(&digest); err != nil {
			return nil, errors.Join(fmt.Errorf("scan incident %s batch: %w", kind, err), rows.Close())
		}
		out[digest] = true
	}
	if err = rows.Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("iterate incident %s batch: %w", kind, err), rows.Close())
	}
	if err = rows.Close(); err != nil {
		return nil, fmt.Errorf("close incident %s batch: %w", kind, err)
	}
	return out, nil
}

func canonicalReleaseDigests(values []string) ([]string, error) {
	if len(values) == 0 || len(values) > releaseIncidentBatchLimit {
		return nil, fmt.Errorf("digest collection size is invalid")
	}
	out := append([]string(nil), values...)
	sort.Strings(out)
	for index, value := range out {
		if !harness.Digest(value).Valid() {
			return nil, fmt.Errorf("digest at index %d is invalid", index)
		}
		if index > 0 && out[index-1] == value {
			return nil, fmt.Errorf("digest collection contains duplicates")
		}
	}
	return out, nil
}

func bindIncidentItems(ctx context.Context, tx *sql.Tx, store *Store, incidentID, kind, state string, digests []string) error {
	statement, args, err := query.NewUpdateBuilder(store.Renderer(), agentReleaseIncidentItemTable).
		Set("incident_id", incidentID).Where(query.And(
		query.Equal("item_kind", kind), query.Equal("action_state", state), query.In("item_digest", stringsToAny(digests)...),
	)).Build()
	if err != nil {
		return fmt.Errorf("build incident %s evidence binding: %w", kind, err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("bind incident %s evidence: %w", kind, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect incident %s evidence binding: %w", kind, err)
	}
	if affected != int64(len(digests)) {
		return fmt.Errorf("incident %s evidence bound %d of %d items", kind, affected, len(digests))
	}
	return nil
}

func buildSnapshotLineageUpdate(store *Store, values []releasegovernance.SnapshotLineageEvidence, now int64) (string, []any) {
	if store == nil || len(values) == 0 {
		return "", nil
	}
	renderer := store.Renderer()
	arguments := make([]any, 0, len(values)*3+2)
	caseParts, inParts := make([]string, len(values)), make([]string, len(values))
	for index, value := range values {
		itemPlaceholder := renderer.Placeholder(len(arguments) + 1)
		arguments = append(arguments, value.SnapshotDigest)
		lineagePlaceholder := renderer.Placeholder(len(arguments) + 1)
		arguments = append(arguments, value.LineageDigest)
		caseParts[index] = "WHEN " + itemPlaceholder + " THEN " + lineagePlaceholder
	}
	updatedPlaceholder := renderer.Placeholder(len(arguments) + 1)
	arguments = append(arguments, now)
	kindPlaceholder := renderer.Placeholder(len(arguments) + 1)
	arguments = append(arguments, "snapshot")
	for index, value := range values {
		inParts[index] = renderer.Placeholder(len(arguments) + 1)
		arguments = append(arguments, value.SnapshotDigest)
	}
	statement := "UPDATE " + renderer.Table(agentReleaseIncidentItemTable) + " SET " + renderer.Identifier("lineage_digest") + " = CASE " + renderer.Identifier("item_digest") + " " + strings.Join(caseParts, " ") + " END, " + renderer.Identifier("updated_at") + " = " + updatedPlaceholder + " WHERE " + renderer.Identifier("item_kind") + " = " + kindPlaceholder + " AND " + renderer.Identifier("item_digest") + " IN (" + strings.Join(inParts, ",") + ")"
	return statement, arguments
}

func stringsToAny(values []string) []any {
	out := make([]any, len(values))
	for index, value := range values {
		out[index] = value
	}
	return out
}

func rollbackReleaseControl(tx *sql.Tx) error {
	if tx == nil {
		return nil
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("rollback Release control transaction: %w", err)
	}
	return nil
}

var (
	_ releasegovernance.ReleaseActivationPort = (*ReleaseControlStore)(nil)
	_ releasegovernance.IncidentAdmissionPort = (*ReleaseControlStore)(nil)
	_ releasegovernance.IncidentEffectPort    = (*ReleaseControlStore)(nil)
	_ releasegovernance.IncidentEvidencePort  = (*ReleaseControlStore)(nil)
	_ releasegovernance.IncidentCachePort     = (*ReleaseControlStore)(nil)
	_ releasegovernance.IncidentLineagePort   = (*ReleaseControlStore)(nil)
	_ releasegovernance.IncidentCorpusPort    = (*IncidentRegressionRecorder)(nil)
)
