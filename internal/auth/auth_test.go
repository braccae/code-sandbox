package auth

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestTokenFileLoading(t *testing.T) {
	tmp := t.TempDir()
	tok, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if len(tok) < 32 {
		t.Fatalf("token too short: %d", len(tok))
	}

	goodPath := filepath.Join(tmp, "good.token")
	if err := os.WriteFile(goodPath, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadTokenFile(goodPath)
	if err != nil {
		t.Fatalf("LoadTokenFile(good): %v", err)
	}
	if loaded != tok {
		t.Fatalf("token mismatch")
	}

	// World-readable file must be rejected.
	badPermPath := filepath.Join(tmp, "badperm.token")
	if err := os.WriteFile(badPermPath, []byte(tok+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokenFile(badPermPath); err == nil {
		t.Fatal("expected error for 0644 token file")
	}

	// Short token must be rejected.
	shortPath := filepath.Join(tmp, "short.token")
	if err := os.WriteFile(shortPath, []byte("tooshort\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokenFile(shortPath); err == nil {
		t.Fatal("expected error for short token")
	}
}

func TestAuthMiddleware(t *testing.T) {
	tok, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	mw, err := NewMiddleware(tok, []string{"127.0.0.1:8787", "sandbox.example.com"})
	if err != nil {
		t.Fatal(err)
	}

	okHandler := mw.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Missing Authorization header.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/mcp", nil)
	rec := httptest.NewRecorder()
	okHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing auth, got %d", rec.Code)
	}

	// Wrong bearer token.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/mcp", nil)
	req.Header.Set("Authorization", "Bearer wrong-token-value")
	rec = httptest.NewRecorder()
	okHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong token, got %d", rec.Code)
	}

	// Forbidden Host header.
	req = httptest.NewRequest(http.MethodPost, "http://evil.example.com/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	okHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed host, got %d", rec.Code)
	}

	// Valid bearer token + allowed host.
	req = httptest.NewRequest(http.MethodPost, "http://sandbox.example.com/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	okHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid auth, got %d", rec.Code)
	}
}
