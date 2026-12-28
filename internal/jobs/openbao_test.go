package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braccae/code-sandbox/internal/audit"
	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/openbao"
	"github.com/braccae/code-sandbox/internal/workspace"
)

type testOpenBaoServer struct {
	mu               sync.Mutex
	srv              *httptest.Server
	caCert           string
	roleIDFile       string
	secretIDFile     string
	dbCalls          int
	revokedLeases    []string
	revokedAccessors []string
	failAll          bool
	seq              int
}

func newTestOpenBaoServer(t *testing.T) *testOpenBaoServer {
	t.Helper()
	s := &testOpenBaoServer{}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/approle/login", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		fail := s.failAll
		s.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"openbao down"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"auth": map[string]any{
				"client_token":   "hvs.approle-test-token",
				"accessor":       "acc-approle-1",
				"lease_duration": 600,
				"renewable":      true,
			},
		})
	})
	mux.HandleFunc("/v1/secret/data/app/cfg", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"data": map[string]any{
					"api_key": "EPHEMERAL_KV_SECRET_98765",
				},
			},
		})
	})
	mux.HandleFunc("/v1/database/creds/readonly", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seq++
		n := s.seq
		s.dbCalls++
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"lease_id":       fmt.Sprintf("database/creds/readonly/lease-%d", n),
			"lease_duration": 300,
			"data": map[string]any{
				"username": fmt.Sprintf("dbuser_%d", n),
				"password": fmt.Sprintf("EPHEMERAL_DB_PASSWORD_%d", n),
			},
		})
	})
	mux.HandleFunc("/v1/auth/token/create/sandbox-job", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seq++
		n := s.seq
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"auth": map[string]any{
				"client_token":   fmt.Sprintf("hvs.EPHEMERAL_CHILD_TOKEN_%d", n),
				"accessor":       fmt.Sprintf("acc-child-%d", n),
				"lease_duration": 120,
				"renewable":      false,
			},
		})
	})
	mux.HandleFunc("/v1/sys/leases/revoke", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			LeaseID string `json:"lease_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.revokedLeases = append(s.revokedLeases, body.LeaseID)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/v1/auth/token/revoke-accessor", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Accessor string `json:"accessor"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.revokedAccessors = append(s.revokedAccessors, body.Accessor)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	s.srv = httptest.NewTLSServer(mux)
	t.Cleanup(s.srv.Close)

	tmp := t.TempDir()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.srv.Certificate().Raw})
	s.caCert = filepath.Join(tmp, "ca.crt")
	if err := os.WriteFile(s.caCert, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	s.roleIDFile = filepath.Join(tmp, "role_id")
	if err := os.WriteFile(s.roleIDFile, []byte("role-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.secretIDFile = filepath.Join(tmp, "secret_id")
	if err := os.WriteFile(s.secretIDFile, []byte("EPHEMERAL_APPROLE_SECRET_ID\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOpenBaoJobInjectionRevocationAndZeroSecretPersistence(t *testing.T) {
	requireBwrap(t)
	obSrv := newTestOpenBaoServer(t)

	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(stateDir, "origin.token")
	if err := os.WriteFile(tokenFile, []byte("SUPER_SECRET_ORIGIN_BEARER_TOKEN_1234567890\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      tokenFile,
		StateDir:       stateDir,
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		BwrapPath:      "/usr/bin/bwrap",
		DefaultProfile: "with-secrets",
		OpenBao: &config.OpenBaoConfig{
			Enabled:                true,
			Address:                obSrv.srv.URL,
			CACert:                 obSrv.caCert,
			RoleIDFile:             obSrv.roleIDFile,
			SecretIDFile:           obSrv.secretIDFile,
			MaxLeaseSeconds:        600,
			DefaultTokenTTLSeconds: 120,
		},
		Profiles: map[string]config.ProfileConfig{
			"with-secrets": {
				Runtime:                  config.RuntimeHost,
				DefaultJobTimeoutSeconds: 30,
				MaxJobTimeoutSeconds:     60,
				MaxOutputBytes:           64 * 1024,
				MaxConcurrentJobs:        4,
				SecretBindings: []config.SecretBinding{
					{Env: "API_KEY", Kind: config.SecretKindKV, Path: "app/cfg", Field: "api_key"},
					{Env: "DB_USER", Kind: config.SecretKindDatabase, Role: "readonly", Field: "username"},
					{Env: "DB_PASS", Kind: config.SecretKindDatabase, Role: "readonly", Field: "password"},
					{Env: "VAULT_TOKEN", Kind: config.SecretKindToken, TokenRole: "sandbox-job", TTLSeconds: 120},
				},
			},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatalf("config validate: %v", err)
	}

	auditor, err := audit.NewLogger(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wsMgr.Create("ws-sec", "with-secrets"); err != nil {
		t.Fatal(err)
	}
	obClient, err := openbao.NewClient(cfg.OpenBao, nil)
	if err != nil {
		t.Fatal(err)
	}
	jobMgr, err := NewManager(cfg, wsMgr)
	if err != nil {
		t.Fatal(err)
	}
	defer jobMgr.Close()
	jobMgr.SetSecretProvider(obClient)
	jobMgr.SetAuditor(auditor)

	// Parent env must still not leak into sandbox when secrets are injected.
	t.Setenv("SANDBOX_PARENT_SECRET", "PARENT_SHOULD_NOT_LEAK")

	// Verify all secrets are present with expected values via SHA-256 digests so
	// the test command itself never embeds literal secret values.
	shaHex := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	wantAPIHash := shaHex("EPHEMERAL_KV_SECRET_98765")
	wantDBPassHash := shaHex("EPHEMERAL_DB_PASSWORD_1")
	wantTokenHash := shaHex("hvs.EPHEMERAL_CHILD_TOKEN_2")

	script := strings.Join([]string{
		"set -e",
		`test "$(printf '%s' "$API_KEY" | sha256sum | cut -d' ' -f1)" = "` + wantAPIHash + `"`,
		`test -n "$DB_USER"`,
		`test "$(printf '%s' "$DB_PASS" | sha256sum | cut -d' ' -f1)" = "` + wantDBPassHash + `"`,
		`test "$(printf '%s' "$VAULT_TOKEN" | sha256sum | cut -d' ' -f1)" = "` + wantTokenHash + `"`,
		`test -z "${SANDBOX_PARENT_SECRET:-}"`,
		`echo "ALL_SECRETS_VERIFIED"`,
	}, "\n")

	meta, _, err := jobMgr.StartJobContext(context.Background(), StartRequest{
		Workspace: "ws-sec",
		Command:   script,
	})
	if err != nil {
		t.Fatalf("StartJobContext: %v", err)
	}
	view, err := jobMgr.GetJob(context.Background(), GetRequest{
		Workspace:   "ws-sec",
		JobID:       meta.JobID,
		WaitSeconds: 10,
	})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if view.Status != StatusSucceeded || !strings.Contains(view.Stdout, "ALL_SECRETS_VERIFIED") {
		t.Fatalf("expected secret verification success, got status=%s err=%s stdout=%q stderr=%q", view.Status, view.Error, view.Stdout, view.Stderr)
	}

	// Verify DB lease was deduped (1 call for both DB_USER and DB_PASS) and revoked on terminal state.
	obSrv.mu.Lock()
	dbCalls := obSrv.dbCalls
	revLeases := append([]string{}, obSrv.revokedLeases...)
	revAccs := append([]string{}, obSrv.revokedAccessors...)
	obSrv.mu.Unlock()
	if dbCalls != 1 {
		t.Fatalf("expected 1 deduped database creds call, got %d", dbCalls)
	}
	if len(revLeases) != 1 || len(revAccs) != 1 {
		t.Fatalf("expected 1 revoked lease and 1 revoked token accessor after job completion, got leases=%v accessors=%v", revLeases, revAccs)
	}

	// Ensure zero secret values appear in spec.json, meta.json, audit.jsonl, or JobView JSON.
	jobDir := filepath.Join(cfg.StateDir, "jobs", meta.JobID)
	specBytes, err := os.ReadFile(filepath.Join(jobDir, "spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	metaBytes, err := os.ReadFile(filepath.Join(jobDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	auditBytes, err := os.ReadFile(filepath.Join(cfg.StateDir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	viewBytes, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for name, blob := range map[string]string{
		"spec.json":   string(specBytes),
		"meta.json":   string(metaBytes),
		"audit.jsonl": string(auditBytes),
		"job_view":    string(viewBytes),
	} {
		for _, secret := range []string{
			"EPHEMERAL_KV_SECRET_98765",
			"EPHEMERAL_DB_PASSWORD_",
			"EPHEMERAL_CHILD_TOKEN_",
			"EPHEMERAL_APPROLE_SECRET_ID",
			"hvs.approle-test-token",
		} {
			if strings.Contains(blob, secret) {
				t.Fatalf("secret %q leaked into %s:\n%s", secret, name, blob)
			}
		}
	}

	// Cancel a running job and verify its leases/tokens are revoked on cancel.
	cancelMeta, _, err := jobMgr.StartJobContext(context.Background(), StartRequest{
		Workspace: "ws-sec",
		Command:   "sleep 30",
	})
	if err != nil {
		t.Fatalf("StartJobContext cancel: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	canceled, err := jobMgr.CancelJob("ws-sec", cancelMeta.JobID)
	if err != nil || canceled.Status != StatusCanceled {
		t.Fatalf("CancelJob: status=%v err=%v", canceled, err)
	}
	obSrv.mu.Lock()
	revLeasesCount := len(obSrv.revokedLeases)
	revAccsCount := len(obSrv.revokedAccessors)
	obSrv.mu.Unlock()
	if revLeasesCount != 2 || revAccsCount != 2 {
		t.Fatalf("expected 2 total revoked leases and accessors after cancel, got leases=%d accessors=%d", revLeasesCount, revAccsCount)
	}

	// Fail closed when OpenBao is unavailable.
	obSrv.mu.Lock()
	obSrv.failAll = true
	obSrv.mu.Unlock()
	obClientFresh, err := openbao.NewClient(cfg.OpenBao, nil)
	if err != nil {
		t.Fatal(err)
	}
	jobMgr.SetSecretProvider(obClientFresh)
	if _, _, err := jobMgr.StartJobContext(context.Background(), StartRequest{
		Workspace: "ws-sec",
		Command:   "echo should-not-run",
	}); err == nil {
		t.Fatal("expected StartJobContext to fail closed when OpenBao is unavailable")
	}
}
