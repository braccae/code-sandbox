package openbao

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braccae/code-sandbox/internal/config"
)

const maxResponseBytes = 1 << 20 // 1 MiB

// ResolvedSecrets holds ephemeral env vars and revocable handles fetched for a single job.
// Secret values live only in Env and must never be persisted or logged.
type ResolvedSecrets struct {
	Env            map[string]string
	LeaseIDs       []string
	TokenAccessors []string
}

// Client authenticates to OpenBao via AppRole and fetches/revokes per-job ephemeral secrets.
type Client struct {
	cfg        *config.OpenBaoConfig
	httpClient *http.Client
	logger     *slog.Logger
	now        func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
	renewable bool
}

// NewClient constructs an HTTPS-only OpenBao client with optional custom CA bundle.
func NewClient(cfg *config.OpenBaoConfig, logger *slog.Logger) (*Client, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, errors.New("openbao is not enabled")
	}
	u, err := url.Parse(cfg.Address)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("openbao address %q must be an https:// URL", cfg.Address)
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if cfg.CACert != "" {
		pool, err := loadCACertPool(cfg.CACert)
		if err != nil {
			return nil, err
		}
		tlsCfg.RootCAs = pool
	}

	timeout := time.Duration(cfg.RequestTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultOpenBaoTimeoutSec) * time.Second
	}

	transport := &http.Transport{
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: timeout,
	}

	httpClient := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			// Never follow redirects so X-Vault-Token cannot be sent to another host.
			return http.ErrUseLastResponse
		},
	}

	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return &Client{
		cfg:        cfg,
		httpClient: httpClient,
		logger:     logger,
		now:        time.Now,
	}, nil
}

// ValidateCredentialFiles checks that runtime OpenBao credential and CA files are readable
// and non-empty without contacting the OpenBao server or returning secret contents.
func ValidateCredentialFiles(cfg *config.OpenBaoConfig) error {
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if cfg.CACert != "" {
		if _, err := loadCACertPool(cfg.CACert); err != nil {
			return err
		}
	}
	if _, err := readTrimmedSecretFile(cfg.RoleIDFile, "role_id_file"); err != nil {
		return err
	}
	if _, err := readTrimmedSecretFile(cfg.SecretIDFile, "secret_id_file"); err != nil {
		return err
	}
	return nil
}

func loadCACertPool(path string) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read openbao ca_cert %q: %w", path, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("parse openbao ca_cert %q: no valid PEM certificates found", path)
	}
	return pool, nil
}

func readTrimmedSecretFile(path, label string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read openbao %s %q: %w", label, path, err)
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return "", fmt.Errorf("openbao %s %q is empty", label, path)
	}
	return val, nil
}

type authBlock struct {
	ClientToken   string `json:"client_token"`
	Accessor      string `json:"accessor"`
	LeaseDuration int    `json:"lease_duration"`
	Renewable     bool   `json:"renewable"`
}

type authResponse struct {
	Auth *authBlock `json:"auth"`
}

type kvV2Response struct {
	Data struct {
		Data map[string]any `json:"data"`
	} `json:"data"`
}

type dbCredsResponse struct {
	LeaseID       string `json:"lease_id"`
	LeaseDuration int    `json:"lease_duration"`
	Data          struct {
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"data"`
}

type apiErrorResponse struct {
	Errors []string `json:"errors"`
}

type dbCacheKey struct {
	mount string
	role  string
}

type dbCredsEntry struct {
	username string
	password string
}

// ResolveBindings fetches all configured secret bindings for a single job.
// Database bindings targeting the same (mount, role) share one OpenBao lease.
// On any required binding failure, already-acquired leases and child tokens are revoked immediately.
func (c *Client) ResolveBindings(ctx context.Context, bindings []config.SecretBinding) (*ResolvedSecrets, error) {
	resolved := &ResolvedSecrets{
		Env: make(map[string]string, len(bindings)),
	}
	if len(bindings) == 0 {
		return resolved, nil
	}

	cleanup := func() {
		if len(resolved.LeaseIDs) == 0 && len(resolved.TokenAccessors) == 0 {
			return
		}
		revCtx, cancel := context.WithTimeout(context.Background(), time.Duration(c.cfg.RequestTimeoutSeconds)*time.Second)
		defer cancel()
		_ = c.RevokeJobSecrets(revCtx, resolved.LeaseIDs, resolved.TokenAccessors)
	}

	dbCache := make(map[dbCacheKey]dbCredsEntry)

	for _, b := range bindings {
		var (
			val string
			err error
		)
		switch b.Kind {
		case config.SecretKindKV:
			val, err = c.fetchKV(ctx, b)
		case config.SecretKindDatabase:
			key := dbCacheKey{mount: b.Mount, role: b.Role}
			entry, ok := dbCache[key]
			if !ok {
				var leaseID string
				entry, leaseID, err = c.fetchDatabaseCreds(ctx, b.Mount, b.Role)
				if err == nil {
					dbCache[key] = entry
					if leaseID != "" {
						resolved.LeaseIDs = append(resolved.LeaseIDs, leaseID)
					}
				}
			}
			if err == nil {
				switch b.Field {
				case "username":
					val = entry.username
				case "password":
					val = entry.password
				default:
					err = fmt.Errorf("unsupported database field %q", b.Field)
				}
				if err == nil && val == "" {
					err = fmt.Errorf("database role %q returned empty %s", b.Role, b.Field)
				}
			}
		case config.SecretKindToken:
			var accessor string
			val, accessor, err = c.createChildToken(ctx, b)
			if err == nil && accessor != "" {
				resolved.TokenAccessors = append(resolved.TokenAccessors, accessor)
			}
		default:
			err = fmt.Errorf("unsupported secret binding kind %q", b.Kind)
		}

		if err != nil {
			if b.IsRequired() {
				cleanup()
				return nil, fmt.Errorf("fetch required %s secret for env %s: %w", b.Kind, b.Env, err)
			}
			c.logger.Warn("optional openbao secret binding skipped",
				"env", b.Env,
				"kind", b.Kind,
				"error", err.Error(),
			)
			continue
		}

		resolved.Env[b.Env] = val
	}

	return resolved, nil
}

// RevokeJobSecrets best-effort revokes database leases and child token accessors.
func (c *Client) RevokeJobSecrets(ctx context.Context, leaseIDs, tokenAccessors []string) error {
	var errs []error
	for _, leaseID := range leaseIDs {
		if leaseID == "" {
			continue
		}
		if err := c.revokeLease(ctx, leaseID); err != nil {
			errs = append(errs, fmt.Errorf("revoke lease: %w", err))
		}
	}
	for _, accessor := range tokenAccessors {
		if accessor == "" {
			continue
		}
		if err := c.revokeTokenAccessor(ctx, accessor); err != nil {
			errs = append(errs, fmt.Errorf("revoke token accessor: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (c *Client) fetchKV(ctx context.Context, b config.SecretBinding) (string, error) {
	mount := b.Mount
	if mount == "" {
		mount = config.DefaultOpenBaoKVMount
	}
	apiPath := "/v1/" + escapePathSegments(mount) + "/data/" + escapePathSegments(b.Path)
	if b.Version > 0 {
		apiPath += "?version=" + strconv.Itoa(b.Version)
	}

	var resp kvV2Response
	if err := c.doAuthedJSON(ctx, http.MethodGet, apiPath, nil, &resp); err != nil {
		return "", err
	}
	if resp.Data.Data == nil {
		return "", fmt.Errorf("kv secret %q has no data", b.Path)
	}
	raw, ok := resp.Data.Data[b.Field]
	if !ok || raw == nil {
		return "", fmt.Errorf("kv secret %q missing field %q", b.Path, b.Field)
	}
	return stringifyScalar(raw)
}

func (c *Client) fetchDatabaseCreds(ctx context.Context, mount, role string) (dbCredsEntry, string, error) {
	if mount == "" {
		mount = config.DefaultOpenBaoDBMount
	}
	apiPath := "/v1/" + escapePathSegments(mount) + "/creds/" + url.PathEscape(role)

	var resp dbCredsResponse
	if err := c.doAuthedJSON(ctx, http.MethodGet, apiPath, nil, &resp); err != nil {
		return dbCredsEntry{}, "", err
	}
	if resp.LeaseDuration > 0 && resp.LeaseDuration > c.cfg.MaxLeaseSeconds {
		if resp.LeaseID != "" {
			_ = c.revokeLease(ctx, resp.LeaseID)
		}
		return dbCredsEntry{}, "", fmt.Errorf("database role %q lease_duration %ds exceeds max_lease_seconds %ds", role, resp.LeaseDuration, c.cfg.MaxLeaseSeconds)
	}
	return dbCredsEntry{
		username: resp.Data.Username,
		password: resp.Data.Password,
	}, resp.LeaseID, nil
}

func (c *Client) createChildToken(ctx context.Context, b config.SecretBinding) (string, string, error) {
	ttlSec := b.TTLSeconds
	if ttlSec <= 0 {
		ttlSec = c.cfg.DefaultTokenTTLSeconds
	}
	if ttlSec <= 0 || ttlSec > c.cfg.MaxLeaseSeconds {
		return "", "", fmt.Errorf("token ttl_seconds %d out of bounds (1..%d)", ttlSec, c.cfg.MaxLeaseSeconds)
	}

	apiPath := "/v1/auth/token/create/" + url.PathEscape(b.TokenRole)
	reqBody := map[string]any{
		"ttl": fmt.Sprintf("%ds", ttlSec),
	}

	var resp authResponse
	if err := c.doAuthedJSON(ctx, http.MethodPost, apiPath, reqBody, &resp); err != nil {
		return "", "", err
	}
	if resp.Auth == nil || resp.Auth.ClientToken == "" {
		return "", "", fmt.Errorf("token role %q returned empty client_token", b.TokenRole)
	}
	if resp.Auth.LeaseDuration > 0 && resp.Auth.LeaseDuration > c.cfg.MaxLeaseSeconds {
		if resp.Auth.Accessor != "" {
			_ = c.revokeTokenAccessor(ctx, resp.Auth.Accessor)
		}
		return "", "", fmt.Errorf("token role %q lease_duration %ds exceeds max_lease_seconds %ds", b.TokenRole, resp.Auth.LeaseDuration, c.cfg.MaxLeaseSeconds)
	}
	return resp.Auth.ClientToken, resp.Auth.Accessor, nil
}

func (c *Client) revokeLease(ctx context.Context, leaseID string) error {
	return c.doAuthedJSON(ctx, http.MethodPut, "/v1/sys/leases/revoke", map[string]string{
		"lease_id": leaseID,
	}, nil)
}

func (c *Client) revokeTokenAccessor(ctx context.Context, accessor string) error {
	return c.doAuthedJSON(ctx, http.MethodPost, "/v1/auth/token/revoke-accessor", map[string]string{
		"accessor": accessor,
	}, nil)
}

func (c *Client) ensureToken(ctx context.Context) (token string, cached bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	renewMargin := time.Duration(c.cfg.RenewBeforeSeconds) * time.Second

	if c.token != "" && now.Before(c.expiresAt.Add(-renewMargin)) {
		return c.token, true, nil
	}

	if c.token != "" && c.renewable && now.Before(c.expiresAt) {
		if err := c.renewSelfLocked(ctx); err == nil {
			return c.token, false, nil
		}
		// Renewal failed (e.g., max TTL reached or revoked); clear and re-login.
		c.token = ""
		c.expiresAt = time.Time{}
		c.renewable = false
	}

	if err := c.loginLocked(ctx); err != nil {
		return "", false, err
	}
	return c.token, false, nil
}

func (c *Client) invalidateToken(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == tok {
		c.token = ""
		c.expiresAt = time.Time{}
		c.renewable = false
	}
}

func (c *Client) loginLocked(ctx context.Context) error {
	roleID, err := readTrimmedSecretFile(c.cfg.RoleIDFile, "role_id_file")
	if err != nil {
		return err
	}
	secretID, err := readTrimmedSecretFile(c.cfg.SecretIDFile, "secret_id_file")
	if err != nil {
		return err
	}

	mount := c.cfg.AppRoleMount
	if mount == "" {
		mount = config.DefaultOpenBaoAppRoleMount
	}
	apiPath := "/v1/auth/" + escapePathSegments(mount) + "/login"

	var resp authResponse
	status, err := c.doRawJSON(ctx, http.MethodPost, apiPath, "", map[string]string{
		"role_id":   roleID,
		"secret_id": secretID,
	}, &resp)
	if err != nil {
		return fmt.Errorf("approle login (status %d): %w", status, err)
	}
	if resp.Auth == nil || resp.Auth.ClientToken == "" {
		return errors.New("approle login returned empty client_token")
	}

	ttl := time.Duration(resp.Auth.LeaseDuration) * time.Second
	if ttl <= 0 {
		ttl = time.Duration(c.cfg.MaxLeaseSeconds) * time.Second
	}
	c.token = resp.Auth.ClientToken
	c.expiresAt = c.now().Add(ttl)
	c.renewable = resp.Auth.Renewable
	return nil
}

func (c *Client) renewSelfLocked(ctx context.Context) error {
	var resp authResponse
	status, err := c.doRawJSON(ctx, http.MethodPost, "/v1/auth/token/renew-self", c.token, map[string]any{}, &resp)
	if err != nil {
		return fmt.Errorf("renew-self (status %d): %w", status, err)
	}
	if resp.Auth == nil || resp.Auth.LeaseDuration <= 0 {
		return errors.New("renew-self returned invalid lease_duration")
	}
	c.expiresAt = c.now().Add(time.Duration(resp.Auth.LeaseDuration) * time.Second)
	c.renewable = resp.Auth.Renewable
	return nil
}

func (c *Client) doAuthedJSON(ctx context.Context, method, apiPath string, reqBody any, respOut any) error {
	tok, wasCached, err := c.ensureToken(ctx)
	if err != nil {
		return err
	}
	status, err := c.doRawJSON(ctx, method, apiPath, tok, reqBody, respOut)
	if err != nil && status == http.StatusForbidden && wasCached {
		// Cached token may have been revoked server-side; force one fresh login and retry.
		c.invalidateToken(tok)
		tok, _, loginErr := c.ensureToken(ctx)
		if loginErr != nil {
			return loginErr
		}
		_, err = c.doRawJSON(ctx, method, apiPath, tok, reqBody, respOut)
	}
	return err
}

func (c *Client) doRawJSON(ctx context.Context, method, apiPath, token string, reqBody any, respOut any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.cfg.Address+apiPath, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("openbao request failed: %w", sanitizeURLError(err))
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read openbao response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return resp.StatusCode, errors.New("openbao response exceeded size limit")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr apiErrorResponse
		if json.Unmarshal(data, &apiErr) == nil && len(apiErr.Errors) > 0 {
			return resp.StatusCode, fmt.Errorf("openbao returned HTTP %d: %s", resp.StatusCode, strings.Join(apiErr.Errors, "; "))
		}
		return resp.StatusCode, fmt.Errorf("openbao returned HTTP %d", resp.StatusCode)
	}

	if respOut != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, respOut); err != nil {
			return resp.StatusCode, fmt.Errorf("decode openbao response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

func escapePathSegments(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

func stringifyScalar(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case bool:
		return strconv.FormatBool(t), nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("unsupported non-scalar secret value type %T", v)
	}
}

func sanitizeURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err
	}
	return err
}
