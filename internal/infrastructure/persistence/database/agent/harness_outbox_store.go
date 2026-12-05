package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	ormdialect "github.com/domainry/domainry-orm/dialect"
)

var ErrHarnessOutboxClaimConflict = errors.New("Harness Outbox claim conflict")

type HarnessOutboxClaim struct {
	ID              int64
	RunNamespace    string
	ScopeKey        string
	RunID           string
	Message         harness.OutboxMessage
	CreatedRevision uint64
	CreatedAt       time.Time
	Attempt         int
	ClaimToken      string
	ClaimExpiresAt  time.Time
}

type HarnessOutboxSettlement struct {
	ID         int64
	ClaimToken string
	Delivered  bool
	RetryAt    time.Time
	ErrorCode  string
}

type HarnessOutboxSettlementReport struct {
	Delivered int
	Retried   int
}

// HarnessOutboxStore owns the physical claim/lease/settlement protocol for
// durable Outbox messages. Claim and settle are collection operations: each
// method executes one set-based PostgreSQL statement regardless of batch size.
type HarnessOutboxStore struct{ store *Store }

func NewHarnessOutboxStore(store *Store) (*HarnessOutboxStore, error) {
	if store == nil || store.Database() == nil || store.Renderer() == nil || store.Profile() == nil {
		return nil, fmt.Errorf("Harness Outbox store dependencies are incomplete")
	}
	if store.Profile().Name() != ormdialect.Postgres {
		return nil, fmt.Errorf("Harness Outbox delivery requires PostgreSQL")
	}
	return &HarnessOutboxStore{store: store}, nil
}

func (outbox *HarnessOutboxStore) ClaimBatch(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]HarnessOutboxClaim, error) {
	if outbox == nil || outbox.store == nil {
		return nil, fmt.Errorf("Harness Outbox store is unavailable")
	}
	owner = strings.TrimSpace(owner)
	if owner == "" || len(owner) > 255 || now.IsZero() || lease < time.Second || lease > 5*time.Minute || limit < 1 || limit > 500 {
		return nil, fmt.Errorf("Harness Outbox claim is invalid")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token, err := newHarnessOutboxClaimToken()
	if err != nil {
		return nil, err
	}
	table := outbox.store.Renderer().Table(harnessRunOutboxTable)
	statement := `WITH candidates AS MATERIALIZED (
    SELECT candidate.id
    FROM ` + table + ` AS candidate
    WHERE (candidate.delivery_status IN ('pending','retry') AND candidate.next_attempt_at <= $1)
       OR (candidate.delivery_status = 'delivering' AND candidate.claim_expires_at <= $1)
    ORDER BY candidate.created_at, candidate.id
    LIMIT $2
    FOR UPDATE SKIP LOCKED
)
UPDATE ` + table + ` AS target
SET delivery_status = 'delivering',
    delivery_attempts = target.delivery_attempts + 1,
    claim_owner = $3,
    claim_token = $4,
    claim_expires_at = $5,
    last_error_code = NULL
FROM candidates
WHERE target.id = candidates.id
RETURNING target.id,target.run_namespace,target.scope_key,target.run_id,target.message_id,target.topic,
          target.payload_json,target.created_revision,target.created_at,target.delivery_attempts,target.claim_expires_at`
	expiresAt := now.UTC().Add(lease)
	rows, err := outbox.store.Database().QueryContext(ctx, statement, now.UTC().UnixMilli(), limit, owner, token, expiresAt.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("claim Harness Outbox batch: %w", err)
	}
	claims := make([]HarnessOutboxClaim, 0, limit)
	for rows.Next() {
		var claim HarnessOutboxClaim
		var payload []byte
		var createdRevision int64
		var createdAt, claimExpiresAt int64
		if err = rows.Scan(
			&claim.ID, &claim.RunNamespace, &claim.ScopeKey, &claim.RunID,
			&claim.Message.ID, &claim.Message.Topic, &payload, &createdRevision,
			&createdAt, &claim.Attempt, &claimExpiresAt,
		); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Harness Outbox claim: %w", err), rows)
		}
		if createdRevision < 1 {
			return nil, errorsJoinClose(fmt.Errorf("Harness Outbox claim %d has invalid revision", claim.ID), rows)
		}
		if err = json.Unmarshal(payload, &claim.Message.Payload); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("decode Harness Outbox claim %d payload: %w", claim.ID, err), rows)
		}
		if !claim.Message.Valid() {
			return nil, errorsJoinClose(fmt.Errorf("Harness Outbox claim %d payload is invalid", claim.ID), rows)
		}
		claim.CreatedRevision = uint64(createdRevision)
		claim.CreatedAt = time.UnixMilli(createdAt).UTC()
		claim.ClaimToken = token
		claim.ClaimExpiresAt = time.UnixMilli(claimExpiresAt).UTC()
		claims = append(claims, claim)
	}
	if err = errorsJoinClose(rows.Err(), rows); err != nil {
		return nil, fmt.Errorf("read Harness Outbox claim batch: %w", err)
	}
	sort.Slice(claims, func(left, right int) bool {
		if claims[left].CreatedAt.Equal(claims[right].CreatedAt) {
			return claims[left].ID < claims[right].ID
		}
		return claims[left].CreatedAt.Before(claims[right].CreatedAt)
	})
	return claims, nil
}

func (outbox *HarnessOutboxStore) SettleBatch(ctx context.Context, owner string, now time.Time, settlements []HarnessOutboxSettlement) (HarnessOutboxSettlementReport, error) {
	if outbox == nil || outbox.store == nil {
		return HarnessOutboxSettlementReport{}, fmt.Errorf("Harness Outbox store is unavailable")
	}
	owner = strings.TrimSpace(owner)
	if owner == "" || len(owner) > 255 || now.IsZero() || len(settlements) == 0 || len(settlements) > 500 {
		return HarnessOutboxSettlementReport{}, fmt.Errorf("Harness Outbox settlement is invalid")
	}
	if err := ctx.Err(); err != nil {
		return HarnessOutboxSettlementReport{}, err
	}
	seen := make(map[int64]struct{}, len(settlements))
	arguments := make([]any, 0, len(settlements)*5+2)
	values := make([]string, len(settlements))
	report := HarnessOutboxSettlementReport{}
	for index, settlement := range settlements {
		settlement.ClaimToken = strings.TrimSpace(settlement.ClaimToken)
		settlement.ErrorCode = strings.TrimSpace(settlement.ErrorCode)
		if settlement.ID < 1 || len(settlement.ClaimToken) != 64 {
			return HarnessOutboxSettlementReport{}, fmt.Errorf("Harness Outbox settlement item %d identity is invalid", index)
		}
		if _, duplicate := seen[settlement.ID]; duplicate {
			return HarnessOutboxSettlementReport{}, fmt.Errorf("Harness Outbox settlement item %d duplicates row %d", index, settlement.ID)
		}
		seen[settlement.ID] = struct{}{}
		if settlement.Delivered {
			if !settlement.RetryAt.IsZero() || settlement.ErrorCode != "" {
				return HarnessOutboxSettlementReport{}, fmt.Errorf("Harness Outbox delivered item %d contains retry state", index)
			}
			report.Delivered++
		} else {
			if !settlement.RetryAt.After(now) || !harnessOutboxErrorCode(settlement.ErrorCode) {
				return HarnessOutboxSettlementReport{}, fmt.Errorf("Harness Outbox retry item %d is invalid", index)
			}
			report.Retried++
		}
		base := len(arguments)
		values[index] = fmt.Sprintf("($%d::bigint,$%d::text,$%d::boolean,$%d::bigint,$%d::text)", base+1, base+2, base+3, base+4, base+5)
		arguments = append(arguments, settlement.ID, settlement.ClaimToken, settlement.Delivered, settlement.RetryAt.UTC().UnixMilli(), settlement.ErrorCode)
	}
	ownerPlaceholder := fmt.Sprintf("$%d", len(arguments)+1)
	arguments = append(arguments, owner)
	nowPlaceholder := fmt.Sprintf("$%d", len(arguments)+1)
	arguments = append(arguments, now.UTC().UnixMilli())
	table := outbox.store.Renderer().Table(harnessRunOutboxTable)
	statement := `WITH input(id,claim_token,delivered,retry_at,error_code) AS (VALUES ` + strings.Join(values, ",") + `),
matched AS MATERIALIZED (
    SELECT target.id
    FROM ` + table + ` AS target
    INNER JOIN input ON input.id = target.id AND input.claim_token = target.claim_token
    WHERE target.delivery_status = 'delivering'
      AND target.claim_owner = ` + ownerPlaceholder + `
      AND target.claim_expires_at > ` + nowPlaceholder + `
),
counts AS (
    SELECT (SELECT COUNT(*) FROM input) AS desired,
           (SELECT COUNT(*) FROM matched) AS matched
),
updated AS (
    UPDATE ` + table + ` AS target
    SET delivery_status = CASE WHEN input.delivered THEN 'delivered' ELSE 'retry' END,
        next_attempt_at = CASE WHEN input.delivered THEN 0 ELSE input.retry_at END,
        claim_owner = '',
        claim_token = '',
        claim_expires_at = 0,
        last_error_code = CASE WHEN input.delivered THEN NULL ELSE input.error_code END,
        delivered_at = CASE WHEN input.delivered THEN ` + nowPlaceholder + ` ELSE NULL END
    FROM input, counts
    WHERE counts.matched = counts.desired
      AND target.id = input.id
      AND target.claim_token = input.claim_token
      AND target.delivery_status = 'delivering'
      AND target.claim_owner = ` + ownerPlaceholder + `
      AND target.claim_expires_at > ` + nowPlaceholder + `
    RETURNING target.id
)
SELECT counts.desired,counts.matched,(SELECT COUNT(*) FROM updated) FROM counts`
	var desired, matched, updated int
	if err := outbox.store.Database().QueryRowContext(ctx, statement, arguments...).Scan(&desired, &matched, &updated); err != nil {
		return HarnessOutboxSettlementReport{}, fmt.Errorf("settle Harness Outbox batch: %w", err)
	}
	if desired != len(settlements) || matched != desired || updated != desired {
		return HarnessOutboxSettlementReport{}, fmt.Errorf("settle Harness Outbox batch desired=%d matched=%d updated=%d: %w", desired, matched, updated, ErrHarnessOutboxClaimConflict)
	}
	return report, nil
}

func newHarnessOutboxClaimToken() (string, error) {
	var value [32]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate Harness Outbox claim token: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func harnessOutboxErrorCode(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	if value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for index, character := range value {
		if character >= 'a' && character <= 'z' || index > 0 && (character >= '0' && character <= '9' || character == '_' || character == '.' || character == '-') {
			continue
		}
		return false
	}
	return true
}
