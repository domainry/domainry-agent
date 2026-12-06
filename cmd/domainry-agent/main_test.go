package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	monitoringsdk "github.com/domainry/domainry-monitoring-sdk"
)

func clearAgentEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("AGENT_RELEASE_MANIFEST_DIGEST", "")
	for _, name := range []string{"AGENT_RELEASE_MANIFEST_FILE", "AGENT_RELEASE_SOURCE_MANIFEST_FILE", "AGENT_RELEASE_BUILD_PROVENANCE_FILE", "AGENT_RELEASE_EVIDENCE_INDEX_FILE", "AGENT_RELEASE_GATE_REPORT_FILE"} {
		t.Setenv(name, "")
	}
	for _, name := range []string{"AGENT_HTTP_BASE_URL", "AGENT_HTTP_API_KEY", "AGENT_HTTP_AGENT_ID", "AGENT_SAAS_API_KEY", "AGENT_SAAS_RUNTIME_ID", "AGENT_CONVERSATION_PROVIDER", "AGENT_CONVERSATION_PROTOCOL", "AGENT_CONVERSATION_BASE_URL", "AGENT_CONVERSATION_MODEL_URL", "AGENT_CONVERSATION_MODEL_API_KEY", "AGENT_CONVERSATION_MODEL", "AGENT_PROVIDER_API_KEY", "AGENT_CONVERSATION_CONTEXT_TOKENS", "AGENT_CONVERSATION_IMAGE_INPUT", "AGENT_CONVERSATION_STRUCTURED_OUTPUT", "AGENT_CONVERSATION_PROTOCOL_CONTINUATION", "AGENT_CONVERSATION_REASONING_EFFORTS", "AGENT_CONVERSATION_REASONING_EFFORT", "AGENT_CONVERSATION_NO_TOOL_REASONING_EFFORT", "AGENT_CONVERSATION_NO_TOOL_MAX_OUTPUT_TOKENS", "AGENT_CONVERSATION_CHAT_MAX_OUTPUT_TOKENS_FIELD"} {
		t.Setenv(name, "")
	}
	for _, name := range []string{"AGENT_CONVERSATION_WORKERS", "AGENT_CONVERSATION_MAX_QUEUED_PER_USER", "AGENT_CONVERSATION_MAX_QUEUED_PER_TENANT", "AGENT_CONVERSATION_MAX_RUNNING_PER_USER", "AGENT_CONVERSATION_MAX_RUNNING_PER_TENANT", "AGENT_CONVERSATION_RUN_TIMEOUT", "AGENT_CONVERSATION_EXTERNAL_CALL_TIMEOUT", "AGENT_CONVERSATION_MODEL_MAX_ATTEMPTS", "AGENT_CONVERSATION_MODEL_RETRY_BASE_DELAY", "AGENT_CONVERSATION_MODEL_RETRY_MAX_DELAY"} {
		t.Setenv(name, "")
	}
	for _, name := range []string{"IDENTITY_ENDPOINT", "IDENTITY_TENANT_ID", "IDENTITY_TENANT_ID", "IDENTITY_ISSUER", "IDENTITY_AUDIENCE", "IDENTITY_SERVICE_ACCESS_TOKEN"} {
		t.Setenv(name, "")
	}
}

func TestStandaloneReleaseConfigurationRequiresBuildProvenance(t *testing.T) {
	clearAgentEnvironment(t)
	t.Setenv("AGENT_RELEASE_MANIFEST_FILE", "release-manifest.json")
	t.Setenv("AGENT_RELEASE_SOURCE_MANIFEST_FILE", "source-manifest.json")
	t.Setenv("AGENT_RELEASE_EVIDENCE_INDEX_FILE", "evidence-index.json")
	t.Setenv("AGENT_RELEASE_GATE_REPORT_FILE", "gate-report.json")
	_, err := registerStandaloneReleaseManifest(t.Context(), nil, "")
	if err == nil || !strings.Contains(err.Error(), "AGENT_RELEASE_BUILD_PROVENANCE_FILE") {
		t.Fatalf("release configuration without Build Provenance was accepted: %v", err)
	}
}

func TestStandaloneReleaseConfigurationRequiresEvidenceIndex(t *testing.T) {
	clearAgentEnvironment(t)
	t.Setenv("AGENT_RELEASE_MANIFEST_FILE", "release-manifest.json")
	t.Setenv("AGENT_RELEASE_SOURCE_MANIFEST_FILE", "source-manifest.json")
	t.Setenv("AGENT_RELEASE_BUILD_PROVENANCE_FILE", "build-provenance.json")
	t.Setenv("AGENT_RELEASE_GATE_REPORT_FILE", "gate-report.json")
	_, err := registerStandaloneReleaseManifest(t.Context(), nil, "")
	if err == nil || !strings.Contains(err.Error(), "AGENT_RELEASE_EVIDENCE_INDEX_FILE") {
		t.Fatalf("release configuration without Evidence Index was accepted: %v", err)
	}
}

func TestConversationOptionsFromEnvironment(t *testing.T) {
	clearAgentEnvironment(t)
	t.Setenv("AGENT_CONVERSATION_WORKERS", "3")
	t.Setenv("AGENT_CONVERSATION_MAX_QUEUED_PER_USER", "7")
	t.Setenv("AGENT_CONVERSATION_MAX_QUEUED_PER_TENANT", "70")
	t.Setenv("AGENT_CONVERSATION_MAX_RUNNING_PER_USER", "2")
	t.Setenv("AGENT_CONVERSATION_MAX_RUNNING_PER_TENANT", "3")
	t.Setenv("AGENT_CONVERSATION_RUN_TIMEOUT", "4m")
	t.Setenv("AGENT_CONVERSATION_EXTERNAL_CALL_TIMEOUT", "45s")
	t.Setenv("AGENT_CONVERSATION_MODEL_MAX_ATTEMPTS", "4")
	t.Setenv("AGENT_CONVERSATION_MODEL_RETRY_BASE_DELAY", "125ms")
	t.Setenv("AGENT_CONVERSATION_MODEL_RETRY_MAX_DELAY", "8s")
	options, err := conversationOptionsFromEnvironment()
	if err != nil || options.Workers != 3 || options.MaxQueuedPerUser != 7 || options.MaxQueuedPerTenant != 70 || options.MaxRunningPerUser != 2 || options.MaxRunningPerTenant != 3 || options.RunTimeout != 4*time.Minute || options.ExternalCallTimeout != 45*time.Second || options.MaxModelAttempts != 4 || options.ModelRetryBaseDelay != 125*time.Millisecond || options.ModelRetryMaxDelay != 8*time.Second {
		t.Fatalf("options=%+v err=%v", options, err)
	}
	t.Setenv("AGENT_CONVERSATION_MAX_RUNNING_PER_USER", "zero")
	if _, err = conversationOptionsFromEnvironment(); err == nil {
		t.Fatal("invalid execution quota accepted")
	}
}

func TestAgentHTTPHandlerRoutesOperationsOnTheSingleListener(t *testing.T) {
	public := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("X-Handler", "public")
		response.WriteHeader(http.StatusNoContent)
	})
	operations := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("X-Handler", "operations")
		response.WriteHeader(http.StatusAccepted)
	})
	handler := agentHTTPHandler(public, operations, nil)

	for _, test := range []struct {
		path string
		want string
		code int
	}{
		{path: "/metrics", want: "operations", code: http.StatusAccepted},
		{path: monitoringsdk.InternalDescriptorPath, want: "operations", code: http.StatusAccepted},
		{path: monitoringsdk.InternalSnapshotPath, want: "operations", code: http.StatusAccepted},
		{path: "/agent/v1/descriptor", want: "public", code: http.StatusNoContent},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, test.path, nil))
		if recorder.Code != test.code || recorder.Header().Get("X-Handler") != test.want {
			t.Fatalf("path %s routed to %q with status %d", test.path, recorder.Header().Get("X-Handler"), recorder.Code)
		}
	}
}

func TestDeployAdmissionGateRejectsPublicWorkAfterDrainStarts(t *testing.T) {
	gate := newDeployAdmissionGate(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusAccepted)
	}))
	before := httptest.NewRecorder()
	gate.ServeHTTP(before, httptest.NewRequest(http.MethodPost, "/agent/v1/conversations", nil))
	if before.Code != http.StatusAccepted {
		t.Fatalf("admission before drain status=%d", before.Code)
	}
	gate.Stop()
	after := httptest.NewRecorder()
	gate.ServeHTTP(after, httptest.NewRequest(http.MethodPost, "/agent/v1/conversations", nil))
	if after.Code != http.StatusServiceUnavailable || after.Header().Get("Retry-After") == "" {
		t.Fatalf("admission during drain status=%d retry_after=%q", after.Code, after.Header().Get("Retry-After"))
	}
}

func TestConversationExecutableStartsWithoutLegacyProvider(t *testing.T) {
	clearAgentEnvironment(t)
	configureIdentityFixture(t)
	t.Setenv("AGENT_SAAS_API_KEY", "service-key")
	t.Setenv("AGENT_SAAS_RUNTIME_ID", "runtime")
	t.Setenv("AGENT_CONVERSATION_PROVIDER", "gateway")
	t.Setenv("AGENT_CONVERSATION_CHAT_MAX_OUTPUT_TOKENS_FIELD", "max_tokens")
	t.Setenv("AGENT_CONVERSATION_MODEL", "glm-5.3-flash-free")
	t.Setenv("AGENT_PROVIDER_API_KEY", "configured-key")
	t.Setenv("AGENT_CONVERSATION_BASE_URL", "https://models.example.com")
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err = agentinfra.EnsureSchema(t.Context(), db, "sqlite", ""); err != nil {
		t.Fatal(err)
	}
	renderer, err := agentinfra.Renderer("sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := agentinfra.NewAgentStore(db, renderer, "sqlite", "runtime")
	if err != nil {
		t.Fatal(err)
	}
	service, closeService, err := openService(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	defer closeService()
	call := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer service-key")
		recorder := httptest.NewRecorder()
		service.Handler().ServeHTTP(recorder, request)
		return recorder
	}
	if got := call("/readyz"); got.Code != 200 {
		t.Fatalf("conversation-only readiness: %d %s", got.Code, got.Body)
	}
	got := call("/agent/v1/descriptor")
	var descriptor agentsdk.Descriptor
	if json.Unmarshal(got.Body.Bytes(), &descriptor) != nil || descriptor.Validate() != nil {
		t.Fatal("invalid descriptor")
	}
	if len(descriptor.Capabilities) != 3 || !descriptor.HasCapability(agentsdk.CapabilityConversationStreamV1) || !descriptor.HasCapability(agentsdk.CapabilityConversationExternalAgentV1) || descriptor.HasCapability(agentsdk.CapabilityScheduledConversationTask) || descriptor.HasCapability(agentsdk.CapabilityTaskStart) {
		t.Fatalf("incorrect capabilities %+v", descriptor.Capabilities)
	}
	closeService()
	if got := call("/readyz"); got.Code != 503 {
		t.Fatalf("stopped worker reported ready: %d", got.Code)
	}
	// No model configuration allows managing stored conversations, but cannot
	// report ready to generate replies or require a legacy provider.
	for _, name := range []string{"AGENT_CONVERSATION_PROVIDER", "AGENT_CONVERSATION_MODEL", "AGENT_PROVIDER_API_KEY", "AGENT_CONVERSATION_BASE_URL"} {
		t.Setenv(name, "")
	}
	service, closeService, err = openService(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	defer closeService()
	if got := call("/readyz"); got.Code != 503 {
		t.Fatalf("missing model reported ready: %d", got.Code)
	}
	closeService()
	t.Setenv("AGENT_CONVERSATION_PROVIDER", "gateway")
	t.Setenv("AGENT_CONVERSATION_MODEL", "glm-5.3-flash-free")
	t.Setenv("AGENT_PROVIDER_API_KEY", "configured-key")
	t.Setenv("AGENT_CONVERSATION_BASE_URL", "https://models.example.com")
	service, closeService, err = openService(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	defer closeService()
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := call("/readyz"); got.Code != 503 {
		t.Fatalf("closed persistence reported ready: %d", got.Code)
	}

}
func TestExecutableRejectsPartialOrMissingProviderConfiguration(t *testing.T) {
	clearAgentEnvironment(t)
	t.Setenv("AGENT_SAAS_API_KEY", "service-key")
	if _, _, err := openService(t.Context(), nil); err == nil {
		t.Fatal("empty configuration accepted")
	}
	t.Setenv("AGENT_HTTP_API_KEY", "key")
	if _, _, err := openService(t.Context(), nil); err == nil {
		t.Fatal("partial legacy configuration accepted")
	}
	t.Setenv("AGENT_HTTP_API_KEY", "")
	t.Setenv("AGENT_CONVERSATION_PROVIDER", "gateway")
	if _, _, err := openService(t.Context(), nil); err == nil {
		t.Fatal("conversation without runtime accepted")
	}
	t.Setenv("AGENT_SAAS_RUNTIME_ID", "runtime")
	if _, _, err := openService(t.Context(), nil); err == nil {
		t.Fatal("Gateway without model or API key accepted")
	}
}
