package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/braccae/code-sandbox/internal/config"
)

// LoadTokenFile reads and validates the high-entropy origin bearer token from disk.
func LoadTokenFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat token file %q: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("token file %q is a directory", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		// Enforce strict permissions? Warn or reject world/group readable?
		// Rejecting world-readable (0004) prevents accidental leaks while still allowing group if needed,
		// but best practice is 0600 (sandbox:sandbox). Let's reject any group/other access.
		return "", fmt.Errorf("token file %q has insecure permissions %04o; must be 0600 or 0400", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read token file %q: %w", path, err)
	}
	token := strings.TrimSpace(string(raw))
	if len(token) < config.MinTokenBytes {
		return "", fmt.Errorf("token in %q is too short (%d bytes); minimum is %d bytes", path, len(token), config.MinTokenBytes)
	}
	return token, nil
}

// GenerateToken returns a cryptographically random 32-byte (256-bit) base64url token (43 chars).
func GenerateToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Middleware enforces an exact Authorization: Bearer <token> header using constant-time comparison,
// and optionally checks the Host header against allowedHosts.
type Middleware struct {
	token        []byte
	allowedHosts map[string]struct{}
}

// NewMiddleware constructs an auth middleware from a validated token.
func NewMiddleware(token string, allowedHosts []string) (*Middleware, error) {
	if len(token) < config.MinTokenBytes {
		return nil, errors.New("bearer token does not meet minimum entropy length")
	}
	var hosts map[string]struct{}
	if len(allowedHosts) > 0 {
		hosts = make(map[string]struct{}, len(allowedHosts))
		for _, h := range allowedHosts {
			h = strings.ToLower(strings.TrimSpace(h))
			if h != "" {
				hosts[h] = struct{}{}
			}
		}
	}
	return &Middleware{
		token:        []byte(token),
		allowedHosts: hosts,
	}, nil
}

// Wrap wraps an http.Handler so every request must present the valid bearer token.
func (m *Middleware) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(m.allowedHosts) > 0 {
			host := strings.ToLower(strings.TrimSpace(r.Host))
			if _, ok := m.allowedHosts[host]; !ok {
				http.Error(w, "forbidden host", http.StatusForbidden)
				return
			}
		}

		hdr := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(hdr, prefix) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sandbox-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		provided := []byte(strings.TrimPrefix(hdr, prefix))
		if len(provided) != len(m.token) || subtle.ConstantTimeCompare(provided, m.token) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sandbox-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
