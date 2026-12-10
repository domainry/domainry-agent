//go:build recovery

package integration_test

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/testsupport/databasetest"
)

var postgresRestartContainerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type postgresRestartRunState struct {
	Status         string
	KernelStatus   string
	Owner          string
	Fence          int64
	LeaseExpiresAt int64
}

func TestConversationRunsConvergeAfterPostgreSQLContainerRestart(t *testing.T) {
	container := os.Getenv("DOMAINRY_TEST_POSTGRES_RESTART_CONTAINER")
	if container == "" {
		t.Skip("DOMAINRY_TEST_POSTGRES_RESTART_CONTAINER is required for the destructive local PostgreSQL restart drill")
	}
	if !postgresRestartContainerPattern.MatchString(container) {
		t.Fatalf("PostgreSQL restart container name %q is invalid", container)
	}

	postgresql := databasetest.OpenPostgreSQL(t)
	if err := agentinfra.EnsureSchema(t.Context(), postgresql.Database(), "postgres", postgresql.Schema()); err != nil {
		t.Fatal(err)
	}
	renderer, err := agentinfra.Renderer("postgres", postgresql.Schema())
	if err != nil {
		t.Fatal(err)
	}
	store, err := agentinfra.NewAgentStore(postgresql.Database(), renderer, "postgres", "postgres-restart-recovery")
	if err != nil {
		t.Fatal(err)
	}
	repository := assembleConversationRepository(t, store)
	authority := conversationAuthority()

	retryModel := conversationStreamingModelFunc(func(context.Context, agentsdk.ConversationModelRequest, func(string) error) (agentsdk.ConversationModelResult, error) {
		return agentsdk.ConversationModelResult{}, &retryableExecutionError{details: agentsdk.ConversationModelFailureDetails{
			Retryable: true, RetryAfter: 6 * time.Second, ErrorCode: "postgres_restart_retry",
		}}
	})
	retryOptions := conversationOptions()
	retryOptions.Lease = 2 * time.Second
	retryOptions.Poll = 20 * time.Millisecond
	retryOptions.MaxModelAttempts = 2
	retryOptions.RunTimeout = 20 * time.Second
	retryOptions.ModelRetryMaxDelay = 10 * time.Second
	retryOptions.ModelRetryMaxElapsed = 20 * time.Second
	retryService, err := conversationassembly.NewService(t.Context(), repository, retryModel, authority.RuntimeID, retryOptions)
	if err != nil {
		t.Fatal(err)
	}
	retryConversation, err := retryService.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "postgres-restart-retry"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	retryRun, err := retryService.Send(t.Context(), retryConversation.ID, agentsdk.ConversationSend{
		ClientMessageID: "postgres-restart-retry", Message: "retry after PostgreSQL restart",
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	runsTable := renderer.Table("_agent_runs")
	waitForPostgresRestartKernelState(t, postgresql, runsTable, retryRun.ID, "retry_scheduled", 5*time.Second)
	if err = retryService.Close(); err != nil {
		t.Fatal(err)
	}

	runningAuthority := postgresRestartAuthority(authority, "running")
	runningConversation, runningRun := enqueuePostgresRestartConversation(t, repository, runningAuthority, "running")
	runningClaim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "dead-running-worker", 5*time.Second)
	if err != nil || !found || runningClaim.Run.ID != runningRun.ID {
		t.Fatalf("prepare running Run claim=%+v found=%t err=%v", runningClaim, found, err)
	}
	staleAuthority := postgresRestartAuthority(authority, "stale")
	staleConversation, staleRun := enqueuePostgresRestartConversation(t, repository, staleAuthority, "stale")
	staleClaim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "dead-stale-worker", time.Second)
	if err != nil || !found || staleClaim.Run.ID != staleRun.ID {
		t.Fatalf("prepare stale Run claim=%+v found=%t err=%v", staleClaim, found, err)
	}
	readyAuthority := postgresRestartAuthority(authority, "ready")
	readyConversation, readyRun := enqueuePostgresRestartConversation(t, repository, readyAuthority, "ready")
	time.Sleep(1100 * time.Millisecond)
	beforeRunning := readPostgresRestartRunState(t, postgresql, runsTable, runningRun.ID)
	beforeStale := readPostgresRestartRunState(t, postgresql, runsTable, staleRun.ID)
	if beforeRunning.Owner != "dead-running-worker" || beforeRunning.LeaseExpiresAt <= time.Now().UnixMilli() {
		t.Fatalf("running Run was not active before PostgreSQL restart: %+v", beforeRunning)
	}
	if beforeStale.Owner != "dead-stale-worker" || beforeStale.LeaseExpiresAt > time.Now().UnixMilli() {
		t.Fatalf("stale Run lease did not expire before PostgreSQL restart: %+v", beforeStale)
	}

	restartCtx, cancelRestart := context.WithTimeout(t.Context(), 30*time.Second)
	output, restartErr := exec.CommandContext(restartCtx, "docker", "restart", container).CombinedOutput()
	cancelRestart()
	if restartErr != nil {
		t.Fatalf("restart PostgreSQL container %q: %v\n%s", container, restartErr, output)
	}
	waitForPostgresRestartReady(t, postgresql, 20*time.Second)
	afterRestartRunning := readPostgresRestartRunState(t, postgresql, runsTable, runningRun.ID)
	if afterRestartRunning.Owner != beforeRunning.Owner || afterRestartRunning.Fence != beforeRunning.Fence {
		t.Fatalf("database restart changed active Run ownership without a claim: before=%+v after=%+v", beforeRunning, afterRestartRunning)
	}

	successModel := conversationStreamingModelFunc(func(_ context.Context, _ agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
		const content = "completed after PostgreSQL restart"
		if err := emit(content); err != nil {
			return agentsdk.ConversationModelResult{}, err
		}
		return agentsdk.ConversationModelResult{Content: content, Model: "postgres-restart-model"}, nil
	})
	workerOptions := retryOptions
	worker, err := conversationassembly.NewService(t.Context(), repository, successModel, authority.RuntimeID, workerOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := worker.Close(); closeErr != nil {
			t.Errorf("close PostgreSQL restart recovery worker: %v", closeErr)
		}
	}()

	for _, target := range []struct {
		name           string
		conversationID string
		runID          string
		authority      agentsdk.ConversationAuthority
	}{
		{name: "ready", conversationID: readyConversation.ID, runID: readyRun.ID, authority: readyAuthority},
		{name: "running", conversationID: runningConversation.ID, runID: runningRun.ID, authority: runningAuthority},
		{name: "retry_scheduled", conversationID: retryConversation.ID, runID: retryRun.ID, authority: authority},
		{name: "stale_lease", conversationID: staleConversation.ID, runID: staleRun.ID, authority: staleAuthority},
	} {
		final := waitForPostgresRestartTerminal(t, worker, target.authority, target.conversationID, target.runID, 12*time.Second)
		if final.Status != "completed" {
			t.Fatalf("%s Run did not converge after PostgreSQL restart: %+v", target.name, final)
		}
		if target.name == "retry_scheduled" {
			if len(final.ModelAttempts) < 2 || final.ModelAttempts[0].Status != "retry_scheduled" || final.ModelAttempts[0].ErrorCode != "provider_failed" {
				t.Fatalf("retry Run lost its durable retry history: %+v", final.ModelAttempts)
			}
		}
	}

	finalRunning := readPostgresRestartRunState(t, postgresql, runsTable, runningRun.ID)
	finalStale := readPostgresRestartRunState(t, postgresql, runsTable, staleRun.ID)
	if finalRunning.Fence != beforeRunning.Fence+1 || finalStale.Fence != beforeStale.Fence+1 {
		t.Fatalf("PostgreSQL restart recovery fences running=%d/%d stale=%d/%d", finalRunning.Fence, beforeRunning.Fence+1, finalStale.Fence, beforeStale.Fence+1)
	}
}

func postgresRestartAuthority(base agentsdk.ConversationAuthority, suffix string) agentsdk.ConversationAuthority {
	base.TenantID += "-" + suffix
	base.UserID += "-" + suffix
	return base
}

func enqueuePostgresRestartConversation(t *testing.T, repository *agentstore.ConversationStore, authority agentsdk.ConversationAuthority, suffix string) (agentsdk.Conversation, agentsdk.ConversationRun) {
	t.Helper()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "postgres-restart-" + suffix}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: "postgres-restart-" + suffix, Message: "recover " + suffix + " Run",
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	return conversation, run
}

func waitForPostgresRestartKernelState(t *testing.T, postgresql *databasetest.PostgreSQL, table, runID, status string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		state := readPostgresRestartRunState(t, postgresql, table, runID)
		if state.KernelStatus == status {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("Run %q did not reach Kernel state %q", runID, status)
}

func waitForPostgresRestartReady(t *testing.T, postgresql *databasetest.PostgreSQL, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		err := postgresql.Database().PingContext(ctx)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("PostgreSQL did not become ready after container restart")
}

func waitForPostgresRestartTerminal(t *testing.T, service agentsdk.ConversationService, authority agentsdk.ConversationAuthority, conversationID, runID string, timeout time.Duration) agentsdk.ConversationRun {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last agentsdk.ConversationRun
	for time.Now().Before(deadline) {
		run, err := service.Run(t.Context(), conversationID, runID, authority)
		if err != nil {
			t.Fatal(err)
		}
		last = run
		if run.Terminal() {
			return run
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("Run %q did not become terminal after PostgreSQL restart: %+v", runID, last)
	return agentsdk.ConversationRun{}
}

func readPostgresRestartRunState(t *testing.T, postgresql *databasetest.PostgreSQL, table, runID string) postgresRestartRunState {
	t.Helper()
	var state postgresRestartRunState
	if err := postgresql.Database().QueryRowContext(t.Context(),
		"SELECT status,kernel_status,lease_owner,fencing_token,lease_expires_at FROM "+table+" WHERE run_kind='conversation' AND run_id=$1", runID,
	).Scan(&state.Status, &state.KernelStatus, &state.Owner, &state.Fence, &state.LeaseExpiresAt); err != nil {
		t.Fatalf("read PostgreSQL restart Run %q: %v", runID, err)
	}
	return state
}

func TestPostgresRestartContainerNameValidation(t *testing.T) {
	for _, value := range []string{"domainry-agent-pg", "postgres_16.1", "pg"} {
		if !postgresRestartContainerPattern.MatchString(value) {
			t.Fatalf("valid container name %q was rejected", value)
		}
	}
	for _, value := range []string{"", "--help", "pg/name", "pg name", "$(touch bad)"} {
		if postgresRestartContainerPattern.MatchString(value) {
			t.Fatalf("invalid container name %q was accepted", value)
		}
	}
}
