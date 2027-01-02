package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	identitysdk "github.com/domainry/domainry-identity-sdk"
)

// Protocol fixture exercises Identity's typed discovery and principal protocol.
// It does not impersonate a production account or connect to a real endpoint.
type identityFixture struct {
	revoked, unavailable, forged atomic.Bool
	checks                       atomic.Int32
	pauseAt                      atomic.Int32
	entered, release             chan struct{}
}

func configureIdentityFixture(t *testing.T) *identityFixture {
	t.Helper()
	state := &identityFixture{entered: make(chan struct{}), release: make(chan struct{})}
	server := httptest.NewUnstartedServer(nil)
	issuer := "http://" + server.Listener.Addr().String()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /identity/discovery", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(identitysdk.Descriptor{ProtocolVersion: identitysdk.CurrentProtocolVersion, BundleVersion: identitysdk.CurrentPolicyBundleVersion, AuthorizationVersion: identitysdk.CurrentAuthorizationContractVersion, Mode: identitysdk.DeploymentModeSaaS, Issuer: issuer, Capabilities: []string{"authentication", "challenge_authentication", "session_tenant_authentication", "action_assurance", "token_verification", "authorization", "principal_resolution", "workflow_workload_identity", "identity_projection", "application_registration", "permission_reconciliation", "project_role_catalog"}})
	})
	mux.HandleFunc("POST /identity/principal/resolve", func(w http.ResponseWriter, r *http.Request) {
		var in identitysdk.PrincipalResolutionRequest
		if json.NewDecoder(r.Body).Decode(&in) != nil || r.Header.Get("X-Domainry-Tenant-ID") != "tenant" || r.Header.Get("X-Domainry-Application-Key") != "agent-runtime" || r.Header.Get("Cookie") != "" {
			t.Error("principal request bypassed configured application scope")
			http.Error(w, "invalid", 400)
			return
		}
		if state.checks.Add(1) == state.pauseAt.Load() {
			close(state.entered)
			select {
			case <-state.release:
			case <-r.Context().Done():
				return
			}
		}
		if state.unavailable.Load() {
			w.WriteHeader(403)
			json.NewEncoder(w).Encode(map[string]string{"code": "identity.application_credential_invalid"})
			return
		}
		if state.revoked.Load() {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{"code": "identity.principal_unavailable"})
			return
		}
		user := string(in.SubjectID)
		if state.forged.Load() {
			user = "another-user"
		}
		json.NewEncoder(w).Encode(identitysdk.PrincipalResolution{
			Principal:    identitysdk.Principal{ContractVersion: identitysdk.PrincipalContextContractVersion, Known: true, TenantID: "tenant", UserID: user, RoleKey: in.RoleKey, AuthorizationRevision: "current-revision"},
			AccessBundle: identitysdk.AccessBundle{ContractVersion: identitysdk.CurrentPolicyBundleVersion, AuthorizationRevision: "current-revision", ExpiresAt: time.Now().Add(time.Minute), Subject: identitysdk.Subject{TenantID: "tenant", SubjectID: in.SubjectID}},
		})
	})
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/identity/discovery" && r.Header.Get("Authorization") != "Bearer identity-service-key" {
			http.Error(w, "denied", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})
	server.Start()
	t.Cleanup(server.Close)
	for key, value := range map[string]string{"IDENTITY_ENDPOINT": server.URL, "IDENTITY_TENANT_ID": "tenant", "IDENTITY_AUDIENCE": "agent-runtime", "IDENTITY_ISSUER": issuer, "IDENTITY_SERVICE_ACCESS_TOKEN": "identity-service-key"} {
		t.Setenv(key, value)
	}
	return state
}
