package agent

import (
	"context"
	"testing"
	"time"
)

func TestAgentMonitoringPostgreSQLReportsPhysicalLockAndPoolWaits(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	database := fixture.postgresql.Database()
	database.SetMaxOpenConns(3)
	database.SetMaxIdleConns(3)
	table := fixture.store.Renderer().Table("_monitoring_database_probe")
	if _, err := database.ExecContext(t.Context(), "CREATE TABLE "+table+" (id INTEGER PRIMARY KEY,value INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), "INSERT INTO "+table+" (id,value) VALUES (1,0)"); err != nil {
		t.Fatal(err)
	}

	lockOwner, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			_ = lockOwner.Rollback()
		}
	}()
	if _, err = lockOwner.ExecContext(t.Context(), "UPDATE "+table+" SET value=1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	blockedDone := make(chan error, 1)
	go func() {
		_, updateErr := database.ExecContext(t.Context(), "UPDATE "+table+" SET value=2 WHERE id=1")
		blockedDone <- updateErr
	}()
	waitForPostgreSQLMonitoringLock(t, fixture, "_monitoring_database_probe")

	heldConnection, err := database.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	poolWaitBefore := database.Stats().WaitCount
	poolWaitDone := make(chan error, 1)
	go func() { poolWaitDone <- database.PingContext(t.Context()) }()
	deadline := time.Now().Add(5 * time.Second)
	for database.Stats().WaitCount <= poolWaitBefore && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if database.Stats().WaitCount <= poolWaitBefore {
		t.Fatal("PostgreSQL pool wait was not observed")
	}
	time.Sleep(20 * time.Millisecond)
	if err = heldConnection.Close(); err != nil {
		t.Fatal(err)
	}
	if err = <-poolWaitDone; err != nil {
		t.Fatal(err)
	}

	snapshot, err := repository.AgentMonitoringSnapshot(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Database.PoolKnown || snapshot.Database.PoolMaxOpen != 3 || snapshot.Database.PoolWaitCount <= poolWaitBefore || snapshot.Database.PoolWaitDuration <= 0 {
		t.Fatalf("PostgreSQL pool monitoring=%+v", snapshot.Database)
	}
	if !snapshot.Database.LockKnown || snapshot.Database.LockWaiters < 1 || snapshot.Database.LongestLockWait <= 0 {
		t.Fatalf("PostgreSQL lock monitoring=%+v", snapshot.Database)
	}
	if err = lockOwner.Rollback(); err != nil {
		t.Fatal(err)
	}
	lockReleased = true
	if err = <-blockedDone; err != nil {
		t.Fatal(err)
	}
}

func waitForPostgreSQLMonitoringLock(t *testing.T, fixture *postgresHarnessFixture, table string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	pattern := "%" + table + "%"
	for time.Now().Before(deadline) {
		var waiters int
		if err := fixture.postgresql.Database().QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE $1", pattern,
		).Scan(&waiters); err != nil {
			t.Fatal(err)
		}
		if waiters > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("PostgreSQL lock wait for %s was not observed", table)
}
