package agent

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/base"
	agentpostgres "github.com/domainry/domainry-agent/internal/infrastructure/persistence/postgres"
	"github.com/jackc/pgx/v5"
)

func TestConversationClaimRecoversAfterPostgreSQLTerminatesTransactionConnection(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "claim-connection-interruption"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: "claim-connection-interruption-message", Message: "interrupt the claim transaction",
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	var initialFence int64
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(),
		"SELECT fencing_token FROM "+fixture.store.Renderer().Table(agentRunTable)+" WHERE run_kind=$1 AND run_id=$2",
		agentRunKindConversation, run.ID,
	).Scan(&initialFence); err != nil {
		t.Fatal(err)
	}

	const owner = "claim-connection-interruption-worker"
	installPostgreSQLOneShotRunUpdatePause(t, fixture, "claim_connection_interruption", "lease_owner", owner)
	type claimResult struct {
		claim agentpersistence.ConversationClaim
		found bool
		err   error
	}
	result := make(chan claimResult, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() {
		claim, found, claimErr := repository.Claim(ctx, authority.RuntimeID, owner, time.Minute)
		result <- claimResult{claim: claim, found: found, err: claimErr}
	}()

	terminatedPID := terminateSleepingPostgreSQLBackend(t, ctx, fixture.postgresql.Database(), fixture.postgresql.Schema())
	claimed := <-result
	if claimed.err != nil || !claimed.found {
		t.Fatalf("claim after terminating PostgreSQL backend %d found=%t err=%v", terminatedPID, claimed.found, claimed.err)
	}
	if claimed.claim.Run.ID != run.ID || claimed.claim.Owner != owner || claimed.claim.Fence != initialFence+1 {
		t.Fatalf("recovered claim=%+v want run=%q owner=%q fence=%d", claimed.claim, run.ID, owner, initialFence+1)
	}
	if _, found, claimErr := repository.Claim(t.Context(), authority.RuntimeID, "claim-connection-interruption-racer", time.Minute); claimErr != nil || found {
		t.Fatalf("second owner after interrupted claim found=%t err=%v", found, claimErr)
	}

	var persistedOwner, status string
	var fence, startedEvents int64
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(),
		"SELECT lease_owner,fencing_token,status FROM "+fixture.store.Renderer().Table(agentRunTable)+" WHERE run_kind=$1 AND run_id=$2",
		agentRunKindConversation, run.ID,
	).Scan(&persistedOwner, &fence, &status); err != nil {
		t.Fatal(err)
	}
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM "+fixture.store.Renderer().Table(conversationItemTable)+" WHERE item_kind=$1 AND run_id=$2 AND CAST(payload_json AS TEXT) LIKE '%\"type\":\"run.started\"%'",
		conversationItemRunEvent, run.ID,
	).Scan(&startedEvents); err != nil {
		t.Fatal(err)
	}
	if persistedOwner != owner || fence != initialFence+1 || status != "running" || startedEvents != 1 {
		t.Fatalf("interrupted claim durable owner=%q fence=%d status=%q started_events=%d", persistedOwner, fence, status, startedEvents)
	}
}

func TestConversationHeartbeatRetriesAfterPostgreSQLTerminatesConnection(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "heartbeat-connection-interruption"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: "heartbeat-connection-interruption-message", Message: "interrupt the heartbeat",
	}, authority); err != nil {
		t.Fatal(err)
	}
	const owner = "heartbeat-connection-interruption-worker"
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, owner, time.Minute)
	if err != nil || !found {
		t.Fatalf("initial claim found=%t err=%v", found, err)
	}
	originalExpiry := claim.ExpiresAt.UnixMilli()
	installPostgreSQLOneShotRunUpdatePause(t, fixture, "heartbeat_connection_interruption", "lease_expires_at", owner)

	type heartbeatResult struct {
		retained bool
		err      error
	}
	result := make(chan heartbeatResult, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() {
		retained, heartbeatErr := repository.Heartbeat(ctx, claim, 2*time.Minute)
		result <- heartbeatResult{retained: retained, err: heartbeatErr}
	}()
	terminatedPID := terminateSleepingPostgreSQLBackend(t, ctx, fixture.postgresql.Database(), fixture.postgresql.Schema())
	heartbeat := <-result
	if heartbeat.err != nil || !heartbeat.retained {
		t.Fatalf("heartbeat after terminating PostgreSQL backend %d retained=%t err=%v", terminatedPID, heartbeat.retained, heartbeat.err)
	}

	var persistedOwner, status string
	var fence, expiry int64
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(),
		"SELECT lease_owner,fencing_token,lease_expires_at,status FROM "+fixture.store.Renderer().Table(agentRunTable)+" WHERE run_kind=$1 AND run_id=$2",
		agentRunKindConversation, claim.Run.ID,
	).Scan(&persistedOwner, &fence, &expiry, &status); err != nil {
		t.Fatal(err)
	}
	if persistedOwner != owner || fence != claim.Fence || expiry <= originalExpiry || status != "running" {
		t.Fatalf("interrupted heartbeat durable owner=%q fence=%d expiry=%d original=%d status=%q", persistedOwner, fence, expiry, originalExpiry, status)
	}
}

func TestHarnessCommitRecoversFromLostPostgreSQLCommitResponse(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	runID := harness.RunID("lost-postgresql-commit-response")
	scope := "lost-postgresql-commit-response-scope"
	fence := harness.LeaseFence{Owner: "lost-postgresql-commit-response-worker", Token: 1}
	state, err := harness.NewState(runID)
	if err != nil {
		t.Fatal(err)
	}
	seedHarnessCommitRun(t, fixture.store, scope, runID, fence)
	decision, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	payload := harnessCommitTestInput(t, "test.lost-postgresql-commit-response", map[string]any{"run_id": runID})
	request := harnessCommitTestRequest(scope, fence, decision)
	request.Events = []harness.DomainEvent{{Kind: "run.started", Payload: payload}}
	request.Outbox = []harness.OutboxMessage{{ID: "lost-commit-response-outbox", Topic: "run.changed", Payload: payload}}

	proxy := newPostgreSQLCommitResponseDropProxy(t, fixture.postgresql.DSN())
	t.Cleanup(func() {
		if closeErr := proxy.Close(); closeErr != nil {
			t.Errorf("close PostgreSQL commit-response proxy: %v", closeErr)
		}
	})
	connection, err := agentpostgres.OpenConnection(t.Context(), base.ConnectionOptions{DSN: proxy.DSN(), Schema: fixture.postgresql.Schema()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := connection.Close(); closeErr != nil {
			t.Errorf("close proxied PostgreSQL connection: %v", closeErr)
		}
	})
	proxiedStore, err := NewStore(connection.DB, fixture.store.Renderer(), agentpostgres.NewEngine(), "lost-postgresql-commit-response")
	if err != nil {
		t.Fatal(err)
	}
	commits, err := NewHarnessCommitStore(proxiedStore)
	if err != nil {
		t.Fatal(err)
	}
	proxy.Arm()
	receipt, err := commits.CommitDecision(t.Context(), request)
	if err != nil {
		t.Fatalf("recover Harness commit after PostgreSQL response loss: %v", err)
	}
	select {
	case <-proxy.Dropped():
	default:
		t.Fatalf("PostgreSQL COMMIT response was not dropped; simple queries=%q", proxy.Queries())
	}
	if !receipt.Valid() || !receipt.Duplicate || receipt.Revision != 1 {
		t.Fatalf("recovered Harness receipt=%+v want valid exact replay at revision 1", receipt)
	}
	committed, found, err := commits.LoadCommittedState(t.Context(), agentRunKindConversation, scope, runID)
	if err != nil || !found || committed.Revision != 1 || committed.Digest != receipt.Digest || !committed.State.Equal(decision.Transition.After) {
		t.Fatalf("committed state=%+v found=%t err=%v", committed, found, err)
	}
	for table, want := range map[string]int64{harnessRunJournalTable: 1, harnessRunOutboxTable: 1} {
		var count int64
		if err = fixture.postgresql.Database().QueryRowContext(t.Context(),
			"SELECT COUNT(*) FROM "+fixture.store.Renderer().Table(table)+" WHERE run_namespace=$1 AND scope_key=$2 AND run_id=$3",
			agentRunKindConversation, scope, runID,
		).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("lost-response table %s rows=%d want=%d", table, count, want)
		}
	}
}

func installPostgreSQLOneShotRunUpdatePause(t *testing.T, fixture *postgresHarnessFixture, suffix, updatedColumn, owner string) {
	t.Helper()
	if fixture == nil || fixture.postgresql == nil || fixture.store == nil || strings.TrimSpace(owner) != owner || owner == "" {
		t.Fatal("PostgreSQL interruption fixture is invalid")
	}
	switch updatedColumn {
	case "lease_owner", "lease_expires_at":
	default:
		t.Fatalf("unsupported PostgreSQL interruption column %q", updatedColumn)
	}
	schema := fixture.postgresql.Schema()
	sequence := `"` + schema + `"."_test_` + suffix + `_sequence"`
	function := `"` + schema + `"."_test_` + suffix + `_pause"`
	trigger := `"_test_` + suffix + `_trigger"`
	ownerLiteral := strings.ReplaceAll(owner, "'", "''")
	statements := []string{
		"CREATE SEQUENCE " + sequence + " START WITH 1",
		"CREATE FUNCTION " + function + "() RETURNS trigger LANGUAGE plpgsql AS $body$ BEGIN " +
			"IF NEW.lease_owner='" + ownerLiteral + "' AND nextval('" + sequence + "'::regclass)=1 THEN PERFORM pg_sleep(30); END IF; RETURN NEW; END $body$",
		"CREATE TRIGGER " + trigger + " BEFORE UPDATE OF " + updatedColumn + " ON " + fixture.store.Renderer().Table(agentRunTable) +
			" FOR EACH ROW EXECUTE FUNCTION " + function + "()",
	}
	for _, statement := range statements {
		if _, err := fixture.postgresql.Database().ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("install PostgreSQL interruption trigger: %v", err)
		}
	}
}

func terminateSleepingPostgreSQLBackend(t *testing.T, ctx context.Context, database *sql.DB, schema string) int64 {
	t.Helper()
	if database == nil || ctx == nil || schema == "" {
		t.Fatal("PostgreSQL interruption backend lookup is invalid")
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var pid int64
		err := database.QueryRowContext(ctx, `
			SELECT pid
			FROM pg_stat_activity
			WHERE pid <> pg_backend_pid()
			  AND datname = current_database()
			  AND state = 'active'
			  AND wait_event = 'PgSleep'
			  AND POSITION($1 IN query) > 0
			ORDER BY query_start
			LIMIT 1`, schema).Scan(&pid)
		if err == nil {
			var terminated bool
			if terminateErr := database.QueryRowContext(ctx, "SELECT pg_terminate_backend($1)", pid).Scan(&terminated); terminateErr != nil {
				t.Fatalf("terminate sleeping PostgreSQL backend %d: %v", pid, terminateErr)
			}
			if !terminated {
				t.Fatalf("PostgreSQL backend %d was not terminated", pid)
			}
			return pid
		}
		if err != sql.ErrNoRows {
			t.Fatalf("locate sleeping PostgreSQL backend: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for sleeping PostgreSQL backend: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

type postgreSQLCommitResponseDropProxy struct {
	listener net.Listener
	upstream string
	dsn      string
	armed    atomic.Bool
	dropped  chan struct{}
	dropOnce sync.Once
	closed   atomic.Bool
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	queries  []string
	wg       sync.WaitGroup
}

func newPostgreSQLCommitResponseDropProxy(t *testing.T, dsn string) *postgreSQLCommitResponseDropProxy {
	t.Helper()
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse PostgreSQL proxy DSN: %v", err)
	}
	if config.Host == "" || config.Port == 0 {
		t.Fatal("PostgreSQL proxy requires a TCP upstream")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for PostgreSQL commit-response proxy: %v", err)
	}
	proxyHost, proxyPortText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		t.Fatalf("parse PostgreSQL proxy address: %v", err)
	}
	proxyPort, err := strconv.ParseUint(proxyPortText, 10, 16)
	if err != nil {
		_ = listener.Close()
		t.Fatalf("parse PostgreSQL proxy port: %v", err)
	}
	upstream := net.JoinHostPort(config.Host, strconv.Itoa(int(config.Port)))
	proxyURL := url.URL{
		Scheme: "postgres", User: url.UserPassword(config.User, config.Password),
		Host: net.JoinHostPort(proxyHost, strconv.FormatUint(proxyPort, 10)), Path: "/" + config.Database,
	}
	query := proxyURL.Query()
	query.Set("sslmode", "disable")
	proxyURL.RawQuery = query.Encode()
	proxy := &postgreSQLCommitResponseDropProxy{
		listener: listener, upstream: upstream, dsn: proxyURL.String(), dropped: make(chan struct{}), conns: make(map[net.Conn]struct{}),
	}
	proxy.wg.Add(1)
	go proxy.accept()
	return proxy
}

func (proxy *postgreSQLCommitResponseDropProxy) DSN() string { return proxy.dsn }

func (proxy *postgreSQLCommitResponseDropProxy) Arm() { proxy.armed.Store(true) }

func (proxy *postgreSQLCommitResponseDropProxy) Dropped() <-chan struct{} { return proxy.dropped }

func (proxy *postgreSQLCommitResponseDropProxy) Queries() []string {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return append([]string(nil), proxy.queries...)
}

func (proxy *postgreSQLCommitResponseDropProxy) accept() {
	defer proxy.wg.Done()
	for {
		client, err := proxy.listener.Accept()
		if err != nil {
			return
		}
		proxy.wg.Add(1)
		go proxy.serve(client)
	}
}

func (proxy *postgreSQLCommitResponseDropProxy) serve(client net.Conn) {
	defer proxy.wg.Done()
	server, err := net.DialTimeout("tcp", proxy.upstream, 5*time.Second)
	if err != nil {
		_ = client.Close()
		return
	}
	proxy.track(client, true)
	proxy.track(server, true)
	defer func() {
		proxy.track(client, false)
		proxy.track(server, false)
		_ = client.Close()
		_ = server.Close()
	}()

	dropResponse := &atomic.Bool{}
	errorsByDirection := make(chan error, 2)
	go func() { errorsByDirection <- proxy.forwardFrontend(server, client, dropResponse) }()
	go func() { errorsByDirection <- proxy.forwardBackend(client, server, dropResponse) }()
	<-errorsByDirection
	_ = client.Close()
	_ = server.Close()
	<-errorsByDirection
}

func (proxy *postgreSQLCommitResponseDropProxy) forwardFrontend(server, client net.Conn, dropResponse *atomic.Bool) error {
	lengthBytes := make([]byte, 4)
	var body []byte
	for {
		if _, err := io.ReadFull(client, lengthBytes); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint32(lengthBytes))
		if length < 8 || length > 1<<20 {
			return errors.New("PostgreSQL startup packet length is invalid")
		}
		body = make([]byte, length-4)
		if _, err := io.ReadFull(client, body); err != nil {
			return err
		}
		if err := writePostgreSQLProxyPacket(server, lengthBytes, body); err != nil {
			return err
		}
		if len(body) >= 4 && binary.BigEndian.Uint32(body[:4]) == 196608 {
			break
		}
	}
	for {
		messageType := make([]byte, 1)
		if _, err := io.ReadFull(client, messageType); err != nil {
			return err
		}
		if _, err := io.ReadFull(client, lengthBytes); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint32(lengthBytes))
		if length < 4 || length > 16<<20 {
			return errors.New("PostgreSQL frontend packet length is invalid")
		}
		body = make([]byte, length-4)
		if _, err := io.ReadFull(client, body); err != nil {
			return err
		}
		if messageType[0] == 'Q' {
			queryText := strings.TrimSpace(strings.TrimRight(string(body), "\x00"))
			proxy.mu.Lock()
			proxy.queries = append(proxy.queries, queryText)
			proxy.mu.Unlock()
			if strings.EqualFold(queryText, "commit") && proxy.armed.CompareAndSwap(true, false) {
				dropResponse.Store(true)
			}
		}
		if err := writePostgreSQLProxyPacket(server, messageType, lengthBytes, body); err != nil {
			return err
		}
	}
}

func (proxy *postgreSQLCommitResponseDropProxy) forwardBackend(client, server net.Conn, dropResponse *atomic.Bool) error {
	buffer := make([]byte, 32<<10)
	for {
		count, err := server.Read(buffer)
		if count > 0 {
			if dropResponse.Load() {
				proxy.dropOnce.Do(func() { close(proxy.dropped) })
				return errors.New("PostgreSQL COMMIT response dropped")
			}
			if writeErr := writePostgreSQLProxyPacket(client, buffer[:count]); writeErr != nil {
				return writeErr
			}
		}
		if err != nil {
			return err
		}
	}
}

func writePostgreSQLProxyPacket(connection net.Conn, parts ...[]byte) error {
	for _, part := range parts {
		for len(part) > 0 {
			written, err := connection.Write(part)
			if err != nil {
				return err
			}
			part = part[written:]
		}
	}
	return nil
}

func (proxy *postgreSQLCommitResponseDropProxy) track(connection net.Conn, add bool) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	if add {
		proxy.conns[connection] = struct{}{}
	} else {
		delete(proxy.conns, connection)
	}
}

func (proxy *postgreSQLCommitResponseDropProxy) Close() error {
	if proxy == nil || !proxy.closed.CompareAndSwap(false, true) {
		return nil
	}
	listenerErr := proxy.listener.Close()
	proxy.mu.Lock()
	for connection := range proxy.conns {
		_ = connection.Close()
	}
	proxy.mu.Unlock()
	proxy.wg.Wait()
	if errors.Is(listenerErr, net.ErrClosed) {
		return nil
	}
	return listenerErr
}
