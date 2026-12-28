package openbao

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braccae/code-sandbox/internal/config"
)

type fakeOpenBao struct {
	mu               sync.Mutex
	server           *httptest.Server
	caCertPath       string
	roleIDFile       string
	secretIDFile     string
	loginCount       int
	renewCount       int
	dbCalls          map[string]int
	revokedLeases    []string
	revokedAccessors []string
	validTokens      map[string]bool
	failRenew        bool
	failKV           bool
	failRevoke       bool
	dbLeaseDuration  int
	tokLeaseDuration int
	seq              int
}

func newFakeOpenBao(t *testing.T) *fakeOpenBao {
	t.Helper()
	f := &fakeOpenBao{
		dbCalls:          make(map[string]int),
		validTokens:      make(map[string]bool),
		dbLeaseDuration:  300,
		tokLeaseDuration: 120,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/approle/login", f.handleLogin)
	mux.HandleFunc("/v1/auth/token/renew-self", f.handleRenewSelf)
	mux.HandleFunc("/v1/secret/data/", f.handleKV)
	mux.HandleFunc("/v1/database/creds/", f.handleDBCreds)
	mux.HandleFunc("/v1/auth/token/create/", f.handleTokenCreate)
	mux.HandleFunc("/v1/sys/leases/revoke", f.handleLeaseRevoke)
	mux.HandleFunc("/v1/auth/token/revoke-accessor", f.handleTokenRevokeAccessor)

	f.server = httptest.NewTLSServer(mux)
	t.Cleanup(f.server.Close)

	tmp := t.TempDir()
	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: f.server.Certificate().Raw,
	})
	f.caCertPath = filepath.Join(tmp, "ca.crt")
	if err := os.WriteFile(f.caCertPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	f.roleIDFile = filepath.Join(tmp, "role_id")
	if err := os.WriteFile(f.roleIDFile, []byte("test-role-id-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.secretIDFile = filepath.Join(tmp, "secret_id")
	if err := os.WriteFile(f.secretIDFile, []byte("SUPER_SECRET_APPROLE_SECRET_ID\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeOpenBao) config() *config.OpenBaoConfig {
	return &config.OpenBaoConfig{
		Enabled:                true,
		Address:                f.server.URL,
		CACert:                 f.caCertPath,
		RoleIDFile:             f.roleIDFile,
		SecretIDFile:           f.secretIDFile,
		AppRoleMount:           "approle",
		RequestTimeoutSeconds:  5,
		MaxLeaseSeconds:        600,
		DefaultTokenTTLSeconds: 120,
		RenewBeforeSeconds:     30,
	}
}

func (f *fakeOpenBao) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	tok := r.Header.Get("X-Vault-Token")
	f.mu.Lock()
	ok := f.validTokens[tok]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"permission denied"}})
		return false
	}
	return true
}

func (f *fakeOpenBao) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RoleID   string `json:"role_id"`
		SecretID string `json:"secret_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if body.RoleID != "test-role-id-123" || body.SecretID != "SUPER_SECRET_APPROLE_SECRET_ID" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"invalid role or secret ID"}})
		return
	}
	f.mu.Lock()
	f.loginCount++
	tok := fmt.Sprintf("hvs.approle-token-%d", f.loginCount)
	f.validTokens[tok] = true
	f.mu.Unlock()

	_ = json.NewEncoder(w).Encode(map[string]any{
		"auth": map[string]any{
			"client_token":   tok,
			"accessor":       fmt.Sprintf("acc-approle-%d", f.loginCount),
			"lease_duration": 100,
			"renewable":      true,
		},
	})
}

func (f *fakeOpenBao) handleRenewSelf(w http.ResponseWriter, r *http.Request) {
	if !f.checkAuth(w, r) {
		return
	}
	f.mu.Lock()
	f.renewCount++
	fail := f.failRenew
	f.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"lease is not renewable"}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"auth": map[string]any{
			"client_token":   r.Header.Get("X-Vault-Token"),
			"lease_duration": 100,
			"renewable":      true,
		},
	})
}

func (f *fakeOpenBao) handleKV(w http.ResponseWriter, r *http.Request) {
	if !f.checkAuth(w, r) {
		return
	}
	f.mu.Lock()
	fail := f.failKV
	f.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"kv denied"}})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/secret/data/")
	if path != "app/config" {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"secret not found"}})
		return
	}
	val := "SUPER_SECRET_KV_VALUE_V1"
	if r.URL.Query().Get("version") == "2" {
		val = "SUPER_SECRET_KV_VALUE_V2"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": map[string]any{
			"data": map[string]any{
				"api_key": val,
			},
		},
	})
}

func (f *fakeOpenBao) handleDBCreds(w http.ResponseWriter, r *http.Request) {
	if !f.checkAuth(w, r) {
		return
	}
	role := strings.TrimPrefix(r.URL.Path, "/v1/database/creds/")
	f.mu.Lock()
	f.seq++
	n := f.seq
	f.dbCalls[role]++
	dur := f.dbLeaseDuration
	f.mu.Unlock()

	_ = json.NewEncoder(w).Encode(map[string]any{
		"lease_id":       fmt.Sprintf("database/creds/%s/lease-%d", role, n),
		"lease_duration": dur,
		"data": map[string]any{
			"username": fmt.Sprintf("v-approle-%s-%d", role, n),
			"password": fmt.Sprintf("SUPER_SECRET_DB_PASS_%d", n),
		},
	})
}

func (f *fakeOpenBao) handleTokenCreate(w http.ResponseWriter, r *http.Request) {
	if !f.checkAuth(w, r) {
		return
	}
	role := strings.TrimPrefix(r.URL.Path, "/v1/auth/token/create/")
	f.mu.Lock()
	f.seq++
	n := f.seq
	dur := f.tokLeaseDuration
	f.mu.Unlock()

	_ = json.NewEncoder(w).Encode(map[string]any{
		"auth": map[string]any{
			"client_token":   fmt.Sprintf("hvs.child-secret-%s-%d", role, n),
			"accessor":       fmt.Sprintf("acc-child-%d", n),
			"lease_duration": dur,
			"renewable":      false,
		},
	})
}

func (f *fakeOpenBao) handleLeaseRevoke(w http.ResponseWriter, r *http.Request) {
	if !f.checkAuth(w, r) {
		return
	}
	f.mu.Lock()
	fail := f.failRevoke
	f.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"revoke denied"}})
		return
	}
	var body struct {
		LeaseID string `json:"lease_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.revokedLeases = append(f.revokedLeases, body.LeaseID)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeOpenBao) handleTokenRevokeAccessor(w http.ResponseWriter, r *http.Request) {
	if !f.checkAuth(w, r) {
		return
	}
	f.mu.Lock()
	fail := f.failRevoke
	f.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"revoke accessor denied"}})
		return
	}
	var body struct {
		Accessor string `json:"accessor"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.revokedAccessors = append(f.revokedAccessors, body.Accessor)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func TestOpenBaoClientAuthRenewReloginAndBindings(t *testing.T) {
	fake := newFakeOpenBao(t)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	client, err := NewClient(fake.config(), logger)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	curTime := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	client.now = func() time.Time { return curTime }

	ctx := context.Background()
	bindings := []config.SecretBinding{
		{Env: "API_KEY", Kind: config.SecretKindKV, Mount: "secret", Path: "app/config", Field: "api_key", Version: 2},
		{Env: "DB_USER", Kind: config.SecretKindDatabase, Mount: "database", Role: "readonly", Field: "username"},
		{Env: "DB_PASS", Kind: config.SecretKindDatabase, Mount: "database", Role: "readonly", Field: "password"},
		{Env: "BAO_TOKEN", Kind: config.SecretKindToken, TokenRole: "sandbox-job", TTLSeconds: 120},
	}

	res, err := client.ResolveBindings(ctx, bindings)
	if err != nil {
		t.Fatalf("ResolveBindings: %v", err)
	}
	if res.Env["API_KEY"] != "SUPER_SECRET_KV_VALUE_V2" {
		t.Fatalf("unexpected API_KEY: %q", res.Env["API_KEY"])
	}
	if !strings.HasPrefix(res.Env["DB_USER"], "v-approle-readonly-") || !strings.HasPrefix(res.Env["DB_PASS"], "SUPER_SECRET_DB_PASS_") {
		t.Fatalf("unexpected DB creds: %+v", res.Env)
	}
	if !strings.HasPrefix(res.Env["BAO_TOKEN"], "hvs.child-secret-sandbox-job-") {
		t.Fatalf("unexpected child token: %q", res.Env["BAO_TOKEN"])
	}
	if fake.dbCalls["readonly"] != 1 {
		t.Fatalf("expected 1 deduped DB call, got %d", fake.dbCalls["readonly"])
	}
	if len(res.LeaseIDs) != 1 || len(res.TokenAccessors) != 1 {
		t.Fatalf("expected 1 lease and 1 accessor, got leases=%v accessors=%v", res.LeaseIDs, res.TokenAccessors)
	}
	if fake.loginCount != 1 {
		t.Fatalf("expected 1 login, got %d", fake.loginCount)
	}

	// Revoke job secrets.
	if err := client.RevokeJobSecrets(ctx, res.LeaseIDs, res.TokenAccessors); err != nil {
		t.Fatalf("RevokeJobSecrets: %v", err)
	}
	if len(fake.revokedLeases) != 1 || len(fake.revokedAccessors) != 1 {
		t.Fatalf("expected 1 revoked lease and 1 revoked accessor, got %v %v", fake.revokedLeases, fake.revokedAccessors)
	}

	// Advance clock into renew window (lease=100s, renewBefore=30s -> at +75s should renew-self, not re-login).
	curTime = curTime.Add(75 * time.Second)
	if _, err := client.ResolveBindings(ctx, []config.SecretBinding{
		{Env: "API_KEY", Kind: config.SecretKindKV, Mount: "secret", Path: "app/config", Field: "api_key"},
	}); err != nil {
		t.Fatalf("ResolveBindings after renew: %v", err)
	}
	if fake.renewCount != 1 || fake.loginCount != 1 {
		t.Fatalf("expected renew=1 login=1, got renew=%d login=%d", fake.renewCount, fake.loginCount)
	}

	// Fail renewal -> should fall back to AppRole re-login.
	fake.failRenew = true
	curTime = curTime.Add(75 * time.Second)
	if _, err := client.ResolveBindings(ctx, []config.SecretBinding{
		{Env: "API_KEY", Kind: config.SecretKindKV, Mount: "secret", Path: "app/config", Field: "api_key"},
	}); err != nil {
		t.Fatalf("ResolveBindings after re-login: %v", err)
	}
	if fake.loginCount != 2 {
		t.Fatalf("expected re-login count=2, got %d", fake.loginCount)
	}

	// Server-side revocation of cached token -> 403 triggers single re-login retry.
	fake.mu.Lock()
	clear(fake.validTokens)
	fake.mu.Unlock()
	if _, err := client.ResolveBindings(ctx, []config.SecretBinding{
		{Env: "API_KEY", Kind: config.SecretKindKV, Mount: "secret", Path: "app/config", Field: "api_key"},
	}); err != nil {
		t.Fatalf("ResolveBindings after 403 re-login: %v", err)
	}
	if fake.loginCount != 3 {
		t.Fatalf("expected re-login count=3 after 403, got %d", fake.loginCount)
	}

	// Verify no secrets or tokens were ever logged.
	logs := logBuf.String()
	for _, secret := range []string{
		"SUPER_SECRET_APPROLE_SECRET_ID",
		"SUPER_SECRET_KV_VALUE",
		"SUPER_SECRET_DB_PASS",
		"hvs.approle-token",
		"hvs.child-secret",
	} {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret %q leaked into logs: %s", secret, logs)
		}
	}
}

func TestOpenBaoClientFailuresRollbackAndBounds(t *testing.T) {
	fake := newFakeOpenBao(t)
	client, err := NewClient(fake.config(), nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// 1. Required binding failure rolls back earlier DB lease and child token.
	fake.failKV = true
	_, err = client.ResolveBindings(ctx, []config.SecretBinding{
		{Env: "DB_USER", Kind: config.SecretKindDatabase, Mount: "database", Role: "ro", Field: "username"},
		{Env: "BAO_TOKEN", Kind: config.SecretKindToken, TokenRole: "job", TTLSeconds: 60},
		{Env: "API_KEY", Kind: config.SecretKindKV, Mount: "secret", Path: "app/config", Field: "api_key"},
	})
	if err == nil {
		t.Fatal("expected error when required KV binding fails")
	}
	if len(fake.revokedLeases) != 1 || len(fake.revokedAccessors) != 1 {
		t.Fatalf("expected partial rollback to revoke 1 lease and 1 accessor, got leases=%v accessors=%v", fake.revokedLeases, fake.revokedAccessors)
	}

	// 2. Optional binding failure skips without failing the job.
	opt := false
	res, err := client.ResolveBindings(ctx, []config.SecretBinding{
		{Env: "OPT_KEY", Kind: config.SecretKindKV, Mount: "secret", Path: "app/config", Field: "api_key", Required: &opt},
	})
	if err != nil {
		t.Fatalf("optional binding should not fail: %v", err)
	}
	if _, exists := res.Env["OPT_KEY"]; exists {
		t.Fatal("failed optional binding should not be injected")
	}
	fake.failKV = false

	// 3. Database lease duration exceeding max_lease_seconds fails closed and revokes lease.
	fake.dbLeaseDuration = 9999
	prevRevoked := len(fake.revokedLeases)
	_, err = client.ResolveBindings(ctx, []config.SecretBinding{
		{Env: "DB_PASS", Kind: config.SecretKindDatabase, Mount: "database", Role: "oversized", Field: "password"},
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds max_lease_seconds") {
		t.Fatalf("expected max_lease_seconds error, got %v", err)
	}
	if len(fake.revokedLeases) != prevRevoked+1 {
		t.Fatalf("expected oversized DB lease to be revoked immediately")
	}
	fake.dbLeaseDuration = 300

	// 4. Child token lease_duration exceeding max_lease_seconds fails closed and revokes accessor.
	fake.tokLeaseDuration = 9999
	prevAcc := len(fake.revokedAccessors)
	_, err = client.ResolveBindings(ctx, []config.SecretBinding{
		{Env: "BAO_TOKEN", Kind: config.SecretKindToken, TokenRole: "oversized", TTLSeconds: 60},
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds max_lease_seconds") {
		t.Fatalf("expected token max_lease_seconds error, got %v", err)
	}
	if len(fake.revokedAccessors) != prevAcc+1 {
		t.Fatalf("expected oversized child token accessor to be revoked immediately")
	}

	// 5. Revoke policy denied returns non-empty error without panicking.
	fake.failRevoke = true
	if err := client.RevokeJobSecrets(ctx, []string{"lease-1"}, []string{"acc-1"}); err == nil {
		t.Fatal("expected error when revoke is denied by policy")
	}
}
