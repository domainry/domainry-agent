package agent

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
)

func commitPostgreSQLHarnessOutboxBatch(t testing.TB, fixture *postgresHarnessFixture, prefix string, size int) {
	t.Helper()
	request := fixture.prepareDispatchRequests(t, prefix, 1, 1)[0]
	request.Outbox = make([]harness.OutboxMessage, size)
	for index := range request.Outbox {
		request.Outbox[index] = harness.OutboxMessage{
			ID: fmt.Sprintf("%s-message-%03d", prefix, index), Topic: "run.changed",
			Payload: harnessCommitTestInput(t, "test.outbox.delivery", map[string]any{"index": index}),
		}
	}
	if _, err := fixture.commits.CommitDecision(t.Context(), request); err != nil {
		t.Fatalf("commit PostgreSQL Harness Outbox batch %s: %v", prefix, err)
	}
}

func TestHarnessOutboxPostgreSQLConcurrentClaimAndBatchSettlement(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	commitPostgreSQLHarnessOutboxBatch(t, fixture, "outbox-concurrent", 100)
	store, err := NewHarnessOutboxStore(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	start := make(chan struct{})
	claimsByWorker := make([][]HarnessOutboxClaim, 8)
	errorsByWorker := make([]error, 8)
	var workers sync.WaitGroup
	workers.Add(len(claimsByWorker))
	for worker := range claimsByWorker {
		go func() {
			defer workers.Done()
			<-start
			claimsByWorker[worker], errorsByWorker[worker] = store.ClaimBatch(t.Context(), "outbox-worker", now, time.Minute, 20)
		}()
	}
	close(start)
	workers.Wait()
	if err = errors.Join(errorsByWorker...); err != nil {
		t.Fatal(err)
	}
	claims := make([]HarnessOutboxClaim, 0, 100)
	for _, batch := range claimsByWorker {
		claims = append(claims, batch...)
	}
	if len(claims) != 100 {
		t.Fatalf("claimed Outbox rows = %d, want 100", len(claims))
	}
	sort.Slice(claims, func(left, right int) bool { return claims[left].ID < claims[right].ID })
	for index := 1; index < len(claims); index++ {
		if claims[index-1].ID == claims[index].ID {
			t.Fatalf("Outbox row %d was claimed twice", claims[index].ID)
		}
	}

	settlements := make([]HarnessOutboxSettlement, len(claims))
	for index, claim := range claims {
		settlements[index] = HarnessOutboxSettlement{ID: claim.ID, ClaimToken: claim.ClaimToken, Delivered: index < 90}
		if index >= 90 {
			settlements[index].RetryAt = now.Add(time.Minute)
			settlements[index].ErrorCode = "publisher_unavailable"
		}
	}
	fixture.postgresql.ResetStatementCount()
	report, err := store.SettleBatch(t.Context(), "outbox-worker", now.Add(time.Second), settlements)
	if err != nil {
		t.Fatal(err)
	}
	if report.Delivered != 90 || report.Retried != 10 || fixture.postgresql.StatementCount() != 1 {
		t.Fatalf("Outbox settlement report=%+v statements=%d", report, fixture.postgresql.StatementCount())
	}
	if early, claimErr := store.ClaimBatch(t.Context(), "outbox-retry-worker", now.Add(30*time.Second), time.Minute, 100); claimErr != nil || len(early) != 0 {
		t.Fatalf("early Outbox retry claims=%d err=%v", len(early), claimErr)
	}
	retries, err := store.ClaimBatch(t.Context(), "outbox-retry-worker", now.Add(2*time.Minute), time.Minute, 100)
	if err != nil || len(retries) != 10 {
		t.Fatalf("Outbox retry claims=%d err=%v", len(retries), err)
	}
	retrySettlements := make([]HarnessOutboxSettlement, len(retries))
	for index, claim := range retries {
		if claim.Attempt != 2 {
			t.Fatalf("Outbox retry attempt=%d want=2", claim.Attempt)
		}
		retrySettlements[index] = HarnessOutboxSettlement{ID: claim.ID, ClaimToken: claim.ClaimToken, Delivered: true}
	}
	if _, err = store.SettleBatch(t.Context(), "outbox-retry-worker", now.Add(2*time.Minute+time.Second), retrySettlements); err != nil {
		t.Fatal(err)
	}

	table := fixture.store.Renderer().Table(harnessRunOutboxTable)
	var total, delivered, attempts, claimed int
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT COUNT(*),COUNT(*) FILTER (WHERE delivery_status='delivered' AND delivered_at IS NOT NULL),SUM(delivery_attempts),COUNT(*) FILTER (WHERE claim_owner<>'' OR claim_token<>'' OR claim_expires_at<>0) FROM `+table).Scan(&total, &delivered, &attempts, &claimed); err != nil {
		t.Fatal(err)
	}
	if total != 100 || delivered != 100 || attempts != 110 || claimed != 0 {
		t.Fatalf("Outbox physical totals=%d delivered=%d attempts=%d claimed=%d", total, delivered, attempts, claimed)
	}
}

func TestHarnessOutboxPostgreSQLSettlementIsAtomicAndLeaseFenced(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	commitPostgreSQLHarnessOutboxBatch(t, fixture, "outbox-fence", 2)
	store, err := NewHarnessOutboxStore(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	claims, err := store.ClaimBatch(t.Context(), "fence-worker", now, time.Minute, 2)
	if err != nil || len(claims) != 2 {
		t.Fatalf("Outbox fence claims=%d err=%v", len(claims), err)
	}
	settlements := []HarnessOutboxSettlement{
		{ID: claims[0].ID, ClaimToken: claims[0].ClaimToken, Delivered: true},
		{ID: claims[1].ID, ClaimToken: strings.Repeat("0", 64), Delivered: true},
	}
	if _, err = store.SettleBatch(t.Context(), "fence-worker", now.Add(time.Second), settlements); !errors.Is(err, ErrHarnessOutboxClaimConflict) {
		t.Fatalf("mixed-fence Outbox settlement error=%v", err)
	}
	table := fixture.store.Renderer().Table(harnessRunOutboxTable)
	var delivering, delivered int
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT COUNT(*) FILTER (WHERE delivery_status='delivering'),COUNT(*) FILTER (WHERE delivery_status='delivered') FROM `+table).Scan(&delivering, &delivered); err != nil {
		t.Fatal(err)
	}
	if delivering != 2 || delivered != 0 {
		t.Fatalf("partially applied Outbox settlement delivering=%d delivered=%d", delivering, delivered)
	}

	takeoverAt := now.Add(time.Minute + time.Second)
	taken, err := store.ClaimBatch(t.Context(), "takeover-worker", takeoverAt, time.Minute, 2)
	if err != nil || len(taken) != 2 {
		t.Fatalf("Outbox lease takeover claims=%d err=%v", len(taken), err)
	}
	if _, err = store.SettleBatch(t.Context(), "fence-worker", takeoverAt.Add(time.Second), []HarnessOutboxSettlement{{ID: claims[0].ID, ClaimToken: claims[0].ClaimToken, Delivered: true}}); !errors.Is(err, ErrHarnessOutboxClaimConflict) {
		t.Fatalf("stale Outbox owner settlement error=%v", err)
	}
	settlements = settlements[:0]
	for _, claim := range taken {
		if claim.Attempt != 2 || claim.ClaimToken == claims[0].ClaimToken || claim.ClaimToken == claims[1].ClaimToken {
			t.Fatalf("Outbox takeover claim = %+v", claim)
		}
		settlements = append(settlements, HarnessOutboxSettlement{ID: claim.ID, ClaimToken: claim.ClaimToken, Delivered: true})
	}
	if _, err = store.SettleBatch(t.Context(), "takeover-worker", takeoverAt.Add(time.Second), settlements); err != nil {
		t.Fatal(err)
	}
}
