package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	RuntimeHost   = "host"
	RuntimePodman = "podman"

	MinTokenBytes        = 32
	HardMaxJobWaitSec    = 20
	DefaultListenAddr    = "127.0.0.1:8787"
	DefaultBwrapPath     = "/usr/bin/bwrap"
	DefaultPodmanPath    = "/usr/bin/podman"
	DefaultMaxReadBytes  = 256 * 1024
	DefaultMaxWriteBytes = 1024 * 1024
	DefaultMaxOutBytes   = 1024 * 1024
	DefaultMaxJobsGlobal = 8
	DefaultMaxJobsWS     = 4
	DefaultSearchMatches = 200

	SecretKindKV       = "kv"
	SecretKindDatabase = "database"
	SecretKindToken    = "token"

	DefaultOpenBaoAppRoleMount = "approle"
	DefaultOpenBaoKVMount      = "secret"
	DefaultOpenBaoDBMount      = "database"
	DefaultOpenBaoTimeoutSec   = 10
	MaxOpenBaoTimeoutSec       = 60
	DefaultOpenBaoMaxLeaseSec  = 600
	DefaultOpenBaoTokenTTLSec  = 300
	DefaultOpenBaoRenewSec     = 60

	DefaultLSPIdleTimeoutSec    = 300
	MaxLSPIdleTimeoutSec        = 3600
	DefaultLSPMaxSessions       = 4
	MaxLSPMaxSessions           = 64
	DefaultLSPRequestTimeoutSec = 15
	MaxLSPRequestTimeoutSec     = 30
	DefaultLSPDiagWaitSec       = 3
	MaxLSPDiagWaitSec           = 15
)

var (
	validNameRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	validEnvKeyRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	validPathSegRe  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	blockedEnvNames = map[string]bool{
		"PATH":             true,
		"HOME":             true,
		"TMPDIR":           true,
		"TEMP":             true,
		"TMP":              true,
		"USER":             true,
		"LOGNAME":          true,
		"SHELL":            true,
		"IFS":              true,
		"ENV":              true,
		"BASH_ENV":         true,
		"UV_CACHE_DIR":     true,
		"PNPM_STORE_DIR":   true,
		"XDG_RUNTIME_DIR":  true,
		"DBUS_SESSION_BUS": true,
	}
)

// Config is the top-level admin configuration loaded on startup.
// Models cannot override profiles, images, host paths, or privileged options.
type Config struct {
	ListenAddr                 string                    `json:"listen_addr"`
	AllowNonLoopback           bool                      `json:"allow_non_loopback,omitempty"`
	AllowedHosts               []string                  `json:"allowed_hosts,omitempty"`
	DisableLocalhostProtection *bool                     `json:"disable_localhost_protection,omitempty"`
	TokenFile                  string                    `json:"token_file"`
	StateDir                   string                    `json:"state_dir"`
	WorkspacesDir              string                    `json:"workspaces_dir"`
	CacheDir                   string                    `json:"cache_dir"`
	SharedHomeDir              string                    `json:"shared_home_dir,omitempty"`
	BwrapPath                  string                    `json:"bwrap_path,omitempty"`
	PodmanPath                 string                    `json:"podman_path,omitempty"`
	EnablePodman               bool                      `json:"enable_podman,omitempty"`
	ROSystemPaths              []string                  `json:"ro_system_paths,omitempty"`
	RWSystemPaths              []string                  `json:"rw_system_paths,omitempty"`
	ROEtcFiles                 []string                  `json:"ro_etc_files,omitempty"`
	SharedCaches               map[string]SharedCacheCfg `json:"shared_caches,omitempty"`
	DefaultProfile             string                    `json:"default_profile"`
	Profiles                   map[string]ProfileConfig  `json:"profiles"`
	MaxConcurrentJobs          int                       `json:"max_concurrent_jobs,omitempty"`
	MaxReadBytes               int64                     `json:"max_read_bytes,omitempty"`
	MaxWriteBytes              int64                     `json:"max_write_bytes,omitempty"`
	MaxSearchMatches           int                       `json:"max_search_matches,omitempty"`
	MaxJobWaitSeconds          int                       `json:"max_job_wait_seconds,omitempty"`
	JSONResponse               bool                      `json:"json_response,omitempty"`
	OpenBao                    *OpenBaoConfig            `json:"openbao,omitempty"`
	LSP                        *LSPConfig                `json:"lsp,omitempty"`
}

// LSPConfig configures optional Language Server Protocol integration for host-runtime workspaces.
// Disabled by default; when enabled, language servers run lazily inside bwrap with scrubbed env.
type LSPConfig struct {
	Enabled               bool                       `json:"enabled"`
	IdleTimeoutSeconds    int                        `json:"idle_timeout_seconds,omitempty"`
	MaxSessions           int                        `json:"max_sessions,omitempty"`
	RequestTimeoutSeconds int                        `json:"request_timeout_seconds,omitempty"`
	Servers               map[string]LSPServerConfig `json:"servers,omitempty"`
}

// LSPServerConfig defines or overrides a language server entry in the LSP registry.
type LSPServerConfig struct {
	Command    []string `json:"command,omitempty"`
	Extensions []string `json:"extensions,omitempty"`
	LanguageID string   `json:"language_id,omitempty"`
	Disabled   bool     `json:"disabled,omitempty"`
}

// DefaultLSPServers returns the built-in language server registry.
func DefaultLSPServers() map[string]LSPServerConfig {
	return map[string]LSPServerConfig{
		"python": {
			Command:    []string{"basedpyright-langserver", "--stdio"},
			Extensions: []string{".py", ".pyi"},
			LanguageID: "python",
		},
		"typescript": {
			Command:    []string{"typescript-language-server", "--stdio"},
			Extensions: []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"},
			LanguageID: "typescript",
		},
		"bash": {
			Command:    []string{"bash-language-server", "start"},
			Extensions: []string{".sh", ".bash"},
			LanguageID: "shellscript",
		},
		"yaml": {
			Command:    []string{"yaml-language-server", "--stdio"},
			Extensions: []string{".yml", ".yaml"},
			LanguageID: "yaml",
		},
		"json": {
			Command:    []string{"vscode-json-language-server", "--stdio"},
			Extensions: []string{".json", ".jsonc"},
			LanguageID: "json",
		},
	}
}

// OpenBaoConfig configures optional OpenBao-backed ephemeral secret injection.
// Disabled by default; credentials and CA files live in runtime paths and are never baked.
type OpenBaoConfig struct {
	Enabled                bool   `json:"enabled"`
	Address                string `json:"address,omitempty"`
	CACert                 string `json:"ca_cert,omitempty"`
	RoleIDFile             string `json:"role_id_file,omitempty"`
	SecretIDFile           string `json:"secret_id_file,omitempty"`
	AppRoleMount           string `json:"approle_mount,omitempty"`
	RequestTimeoutSeconds  int    `json:"request_timeout_seconds,omitempty"`
	MaxLeaseSeconds        int    `json:"max_lease_seconds,omitempty"`
	DefaultTokenTTLSeconds int    `json:"default_token_ttl_seconds,omitempty"`
	RenewBeforeSeconds     int    `json:"renew_before_seconds,omitempty"`
}

// SecretBinding is an admin-defined per-profile secret injected into sandbox job env.
// Models cannot specify or override secret paths, roles, or TTLs.
type SecretBinding struct {
	Env        string `json:"env"`
	Kind       string `json:"kind"` // "kv", "database", or "token"
	Required   *bool  `json:"required,omitempty"`
	Mount      string `json:"mount,omitempty"`
	Path       string `json:"path,omitempty"`
	Field      string `json:"field,omitempty"`
	Version    int    `json:"version,omitempty"`
	Role       string `json:"role,omitempty"`
	TokenRole  string `json:"token_role,omitempty"`
	TTLSeconds int    `json:"ttl_seconds,omitempty"`
}

// IsRequired reports whether failure to fetch this binding fails the job closed (default true).
func (b SecretBinding) IsRequired() bool {
	if b.Required == nil {
		return true
	}
	return *b.Required
}

// SharedCacheCfg maps a named cache subdirectory under CacheDir into the sandbox.
type SharedCacheCfg struct {
	Subdir    string `json:"subdir"`
	MountPath string `json:"mount_path"`
	EnvVar    string `json:"env_var,omitempty"`
}

// ResourceLimits defines per-job limits applied inside the sandbox.
type ResourceLimits struct {
	CPUTimeSeconds int `json:"cpu_time_seconds,omitempty"`
	MaxFileSizeMB  int `json:"max_file_size_mb,omitempty"`
	MaxOpenFiles   int `json:"max_open_files,omitempty"`
	MaxProcesses   int `json:"max_processes,omitempty"`
	MemoryMB       int `json:"memory_mb,omitempty"`
}

// ProfileConfig is an admin-defined execution profile.
type ProfileConfig struct {
	Description              string            `json:"description,omitempty"`
	Runtime                  string            `json:"runtime,omitempty"` // "host" (default) or "podman"
	Image                    string            `json:"image,omitempty"`   // required for runtime="podman"
	AllowedCommands          []string          `json:"allowed_commands,omitempty"`
	PathEnv                  string            `json:"path_env,omitempty"`
	ExtraROPaths             []string          `json:"extra_ro_paths,omitempty"`
	ExtraEnv                 map[string]string `json:"extra_env,omitempty"`
	SharedCaches             []string          `json:"shared_caches,omitempty"`
	DefaultJobTimeoutSeconds int               `json:"default_job_timeout_seconds,omitempty"`
	MaxJobTimeoutSeconds     int               `json:"max_job_timeout_seconds,omitempty"`
	MaxOutputBytes           int64             `json:"max_output_bytes,omitempty"`
	MaxConcurrentJobs        int               `json:"max_concurrent_jobs,omitempty"`
	Limits                   ResourceLimits    `json:"limits,omitempty"`
	SecretBindings           []SecretBinding   `json:"secret_bindings,omitempty"`
}

// DefaultROSystemPaths returns the default curated read-only host system directories.
func DefaultROSystemPaths() []string {
	return []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/opt"}
}

// DefaultROEtcFiles returns the default curated /etc files/dirs for TLS, DNS, and dynamic linking.
func DefaultROEtcFiles() []string {
	return []string{
		"/etc/resolv.conf",
		"/etc/hosts",
		"/etc/nsswitch.conf",
		"/etc/ssl",
		"/etc/ca-certificates",
		"/etc/pki",
		"/etc/ld.so.cache",
		"/etc/ld.so.conf",
		"/etc/ld.so.conf.d",
		"/etc/alternatives",
		"/etc/localtime",
	}
}

// DefaultSharedCaches returns default shared uv and pnpm cache definitions.
func DefaultSharedCaches() map[string]SharedCacheCfg {
	return map[string]SharedCacheCfg{
		"uv": {
			Subdir:    "uv",
			MountPath: "/cache/uv",
			EnvVar:    "UV_CACHE_DIR",
		},
		"pnpm": {
			Subdir:    "pnpm",
			MountPath: "/cache/pnpm",
			EnvVar:    "PNPM_STORE_DIR",
		},
	}
}

// Load reads, applies defaults, and strictly validates a JSON config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	var cfg Config
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaultsAndValidate fills sensible defaults and enforces all security invariants.
func (c *Config) ApplyDefaultsAndValidate() error {
	if c.ListenAddr == "" {
		c.ListenAddr = DefaultListenAddr
	}
	host, port, err := net.SplitHostPort(c.ListenAddr)
	if err != nil || port == "" {
		return fmt.Errorf("invalid listen_addr %q: must be host:port", c.ListenAddr)
	}
	if !c.AllowNonLoopback && !isLoopbackHost(host) {
		return fmt.Errorf("listen_addr %q is not loopback; bind to 127.0.0.1/::1/localhost or set allow_non_loopback=true", c.ListenAddr)
	}

	if c.DisableLocalhostProtection == nil {
		t := true
		c.DisableLocalhostProtection = &t
	}

	if c.TokenFile == "" {
		return errors.New("token_file is required")
	}
	if !filepath.IsAbs(c.TokenFile) {
		return fmt.Errorf("token_file %q must be an absolute path", c.TokenFile)
	}

	for name, p := range map[string]*string{
		"state_dir":      &c.StateDir,
		"workspaces_dir": &c.WorkspacesDir,
		"cache_dir":      &c.CacheDir,
	} {
		if *p == "" {
			return fmt.Errorf("%s is required", name)
		}
		if !filepath.IsAbs(*p) {
			return fmt.Errorf("%s %q must be an absolute path", name, *p)
		}
		*p = filepath.Clean(*p)
	}
	c.TokenFile = filepath.Clean(c.TokenFile)
	if c.SharedHomeDir != "" {
		if !filepath.IsAbs(c.SharedHomeDir) {
			return fmt.Errorf("shared_home_dir %q must be an absolute path", c.SharedHomeDir)
		}
		c.SharedHomeDir = filepath.Clean(c.SharedHomeDir)
	}

	// Ensure state_dir and token_file cannot overlap with workspaces_dir or cache_dir.
	if pathsOverlap(c.StateDir, c.WorkspacesDir) {
		return fmt.Errorf("state_dir %q and workspaces_dir %q must not overlap", c.StateDir, c.WorkspacesDir)
	}
	if pathsOverlap(c.StateDir, c.CacheDir) {
		return fmt.Errorf("state_dir %q and cache_dir %q must not overlap", c.StateDir, c.CacheDir)
	}
	if pathsOverlap(c.WorkspacesDir, c.CacheDir) {
		return fmt.Errorf("workspaces_dir %q and cache_dir %q must not overlap", c.WorkspacesDir, c.CacheDir)
	}
	if pathsOverlap(c.TokenFile, c.WorkspacesDir) || pathsOverlap(c.TokenFile, c.CacheDir) {
		return fmt.Errorf("token_file %q must not be inside workspaces_dir or cache_dir", c.TokenFile)
	}
	if c.SharedHomeDir != "" {
		for name, p := range map[string]string{
			"state_dir": c.StateDir, "token_file": c.TokenFile,
			"workspaces_dir": c.WorkspacesDir, "cache_dir": c.CacheDir,
		} {
			if pathsOverlap(c.SharedHomeDir, p) {
				return fmt.Errorf("shared_home_dir %q must not overlap %s %q", c.SharedHomeDir, name, p)
			}
		}
	}

	type protectedPath struct {
		name string
		path string
	}
	protectedPaths := []protectedPath{
		{name: "state_dir", path: c.StateDir},
		{name: "token_file", path: c.TokenFile},
	}
	if c.SharedHomeDir != "" {
		protectedPaths = append(protectedPaths, protectedPath{name: "shared_home_dir", path: c.SharedHomeDir})
	}
	if c.OpenBao != nil && c.OpenBao.Enabled {
		if err := c.validateOpenBaoConfig(); err != nil {
			return fmt.Errorf("openbao: %w", err)
		}
		protectedPaths = append(protectedPaths,
			protectedPath{name: "openbao.role_id_file", path: c.OpenBao.RoleIDFile},
			protectedPath{name: "openbao.secret_id_file", path: c.OpenBao.SecretIDFile},
		)
	}

	if c.LSP != nil {
		if err := c.validateLSPConfig(); err != nil {
			return fmt.Errorf("lsp: %w", err)
		}
	}

	if c.BwrapPath == "" {
		c.BwrapPath = DefaultBwrapPath
	}
	if !filepath.IsAbs(c.BwrapPath) {
		return fmt.Errorf("bwrap_path %q must be an absolute path", c.BwrapPath)
	}
	if c.PodmanPath == "" {
		c.PodmanPath = DefaultPodmanPath
	}
	if !filepath.IsAbs(c.PodmanPath) {
		return fmt.Errorf("podman_path %q must be an absolute path", c.PodmanPath)
	}

	if len(c.ROSystemPaths) == 0 {
		c.ROSystemPaths = DefaultROSystemPaths()
	}
	for _, p := range c.ROSystemPaths {
		if err := validateROBindPath(p, func(clean string) error {
			for _, prot := range protectedPaths {
				if prot.path != "" && pathsOverlap(clean, prot.path) {
					return fmt.Errorf("bind path %q overlaps %s %q", clean, prot.name, prot.path)
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("ro_system_paths: %w", err)
		}
	}

	// Admin-selected host paths exposed read-write to sandbox commands (for
	// example the shared Nix store at /nix). They are never allowed to overlap
	// service state/secrets, workspaces, caches, or the read-only system binds.
	for _, p := range c.RWSystemPaths {
		if err := validateROBindPath(p, func(clean string) error {
			for _, prot := range protectedPaths {
				if prot.path != "" && pathsOverlap(clean, prot.path) {
					return fmt.Errorf("bind path %q overlaps %s %q", clean, prot.name, prot.path)
				}
			}
			for _, ro := range append(append([]string{}, c.ROSystemPaths...), c.ROEtcFiles...) {
				if ro != "" && pathsOverlap(clean, filepath.Clean(ro)) {
					return fmt.Errorf("read-write bind path %q overlaps read-only path %q", clean, ro)
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("rw_system_paths: %w", err)
		}
	}

	if len(c.ROEtcFiles) == 0 {
		c.ROEtcFiles = DefaultROEtcFiles()
	}
	for _, p := range c.ROEtcFiles {
		if err := validateROBindPath(p, func(clean string) error {
			for _, prot := range protectedPaths {
				if prot.path != "" && pathsOverlap(clean, prot.path) {
					return fmt.Errorf("bind path %q overlaps %s %q", clean, prot.name, prot.path)
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("ro_etc_files: %w", err)
		}
	}

	if c.SharedCaches == nil {
		c.SharedCaches = DefaultSharedCaches()
	}
	for name, sc := range c.SharedCaches {
		if !IsValidIdentifier(name) {
			return fmt.Errorf("invalid shared_caches key %q", name)
		}
		if sc.Subdir == "" || filepath.IsAbs(sc.Subdir) || strings.Contains(sc.Subdir, "..") {
			return fmt.Errorf("shared_caches[%q].subdir %q must be a clean relative path", name, sc.Subdir)
		}
		if sc.MountPath == "" || !filepath.IsAbs(sc.MountPath) {
			return fmt.Errorf("shared_caches[%q].mount_path %q must be an absolute path", name, sc.MountPath)
		}
	}

	if c.MaxConcurrentJobs <= 0 {
		c.MaxConcurrentJobs = DefaultMaxJobsGlobal
	}
	if c.MaxReadBytes <= 0 {
		c.MaxReadBytes = DefaultMaxReadBytes
	}
	if c.MaxWriteBytes <= 0 {
		c.MaxWriteBytes = DefaultMaxWriteBytes
	}
	if c.MaxSearchMatches <= 0 {
		c.MaxSearchMatches = DefaultSearchMatches
	}
	if c.MaxJobWaitSeconds <= 0 || c.MaxJobWaitSeconds > HardMaxJobWaitSec {
		c.MaxJobWaitSeconds = HardMaxJobWaitSec
	}

	if len(c.Profiles) == 0 {
		return errors.New("at least one profile must be configured")
	}
	if c.DefaultProfile == "" {
		return errors.New("default_profile is required")
	}
	if _, ok := c.Profiles[c.DefaultProfile]; !ok {
		return fmt.Errorf("default_profile %q not found in profiles", c.DefaultProfile)
	}

	for name, prof := range c.Profiles {
		if !IsValidIdentifier(name) {
			return fmt.Errorf("invalid profile name %q", name)
		}
		if prof.Runtime == "" {
			prof.Runtime = RuntimeHost
		}
		switch prof.Runtime {
		case RuntimeHost:
			if prof.Image != "" {
				return fmt.Errorf("profile %q: image must be empty for runtime=host", name)
			}
		case RuntimePodman:
			if !c.EnablePodman {
				return fmt.Errorf("profile %q uses runtime=podman, but enable_podman is false", name)
			}
			if strings.TrimSpace(prof.Image) == "" {
				return fmt.Errorf("profile %q: pinned image is required for runtime=podman", name)
			}
		default:
			return fmt.Errorf("profile %q: unsupported runtime %q (must be %q or %q)", name, prof.Runtime, RuntimeHost, RuntimePodman)
		}

		if prof.PathEnv == "" {
			prof.PathEnv = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
		}
		if prof.DefaultJobTimeoutSeconds <= 0 {
			prof.DefaultJobTimeoutSeconds = 120
		}
		if prof.MaxJobTimeoutSeconds <= 0 {
			prof.MaxJobTimeoutSeconds = 600
		}
		if prof.DefaultJobTimeoutSeconds > prof.MaxJobTimeoutSeconds {
			prof.DefaultJobTimeoutSeconds = prof.MaxJobTimeoutSeconds
		}
		if prof.MaxOutputBytes <= 0 {
			prof.MaxOutputBytes = DefaultMaxOutBytes
		}
		if prof.MaxConcurrentJobs <= 0 {
			prof.MaxConcurrentJobs = DefaultMaxJobsWS
		}
		if prof.Limits.MaxOpenFiles <= 0 {
			prof.Limits.MaxOpenFiles = 1024
		}
		if prof.Limits.MaxFileSizeMB <= 0 {
			prof.Limits.MaxFileSizeMB = 256
		}
		for _, p := range prof.ExtraROPaths {
			if err := validateROBindPath(p, func(clean string) error {
				for _, prot := range protectedPaths {
					if prot.path != "" && pathsOverlap(clean, prot.path) {
						return fmt.Errorf("bind path %q overlaps %s %q", clean, prot.name, prot.path)
					}
				}
				return nil
			}); err != nil {
				return fmt.Errorf("profile %q extra_ro_paths: %w", name, err)
			}
		}
		for _, cn := range prof.SharedCaches {
			if _, ok := c.SharedCaches[cn]; !ok {
				return fmt.Errorf("profile %q references unknown shared cache %q", name, cn)
			}
		}
		if err := c.validateSecretBindings(name, prof.SecretBindings); err != nil {
			return err
		}
		c.Profiles[name] = prof
	}

	return nil
}

// ValidateEnvKey verifies an environment variable name is syntactically valid and not in the blocked set.
func ValidateEnvKey(k string) error {
	if !validEnvKeyRe.MatchString(k) {
		return fmt.Errorf("invalid env variable name %q", k)
	}
	upper := strings.ToUpper(k)
	if blockedEnvNames[upper] || strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
		return fmt.Errorf("env variable %q is not permitted", k)
	}
	return nil
}

func (c *Config) validateOpenBaoConfig() error {
	ob := c.OpenBao
	addr := strings.TrimSpace(ob.Address)
	if addr == "" {
		return errors.New("address is required when enabled")
	}
	u, err := url.Parse(addr)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("address %q must be a clean https:// URL", ob.Address)
	}
	ob.Address = strings.TrimRight(addr, "/")

	if ob.CACert != "" {
		if !filepath.IsAbs(ob.CACert) {
			return fmt.Errorf("ca_cert %q must be an absolute path", ob.CACert)
		}
		ob.CACert = filepath.Clean(ob.CACert)
		if pathsOverlap(ob.CACert, c.WorkspacesDir) || pathsOverlap(ob.CACert, c.CacheDir) {
			return fmt.Errorf("ca_cert %q must not overlap workspaces_dir or cache_dir", ob.CACert)
		}
	}

	for field, p := range map[string]*string{
		"role_id_file":   &ob.RoleIDFile,
		"secret_id_file": &ob.SecretIDFile,
	} {
		if *p == "" {
			return fmt.Errorf("%s is required when enabled", field)
		}
		if !filepath.IsAbs(*p) {
			return fmt.Errorf("%s %q must be an absolute path", field, *p)
		}
		*p = filepath.Clean(*p)
		if pathsOverlap(*p, c.WorkspacesDir) || pathsOverlap(*p, c.CacheDir) {
			return fmt.Errorf("%s %q must not overlap workspaces_dir or cache_dir", field, *p)
		}
	}

	if ob.AppRoleMount == "" {
		ob.AppRoleMount = DefaultOpenBaoAppRoleMount
	}
	mount, err := cleanOpenBaoPath(ob.AppRoleMount)
	if err != nil {
		return fmt.Errorf("approle_mount %q: %w", ob.AppRoleMount, err)
	}
	ob.AppRoleMount = mount

	if ob.RequestTimeoutSeconds < 0 {
		return errors.New("request_timeout_seconds must not be negative")
	}
	if ob.RequestTimeoutSeconds == 0 {
		ob.RequestTimeoutSeconds = DefaultOpenBaoTimeoutSec
	}
	if ob.RequestTimeoutSeconds > MaxOpenBaoTimeoutSec {
		return fmt.Errorf("request_timeout_seconds %d exceeds maximum %d", ob.RequestTimeoutSeconds, MaxOpenBaoTimeoutSec)
	}

	if ob.MaxLeaseSeconds < 0 {
		return errors.New("max_lease_seconds must not be negative")
	}
	if ob.MaxLeaseSeconds == 0 {
		ob.MaxLeaseSeconds = DefaultOpenBaoMaxLeaseSec
	}

	if ob.DefaultTokenTTLSeconds < 0 {
		return errors.New("default_token_ttl_seconds must not be negative")
	}
	if ob.DefaultTokenTTLSeconds == 0 {
		ob.DefaultTokenTTLSeconds = DefaultOpenBaoTokenTTLSec
		if ob.DefaultTokenTTLSeconds > ob.MaxLeaseSeconds {
			ob.DefaultTokenTTLSeconds = ob.MaxLeaseSeconds
		}
	}
	if ob.DefaultTokenTTLSeconds > ob.MaxLeaseSeconds {
		return fmt.Errorf("default_token_ttl_seconds %d exceeds max_lease_seconds %d", ob.DefaultTokenTTLSeconds, ob.MaxLeaseSeconds)
	}

	if ob.RenewBeforeSeconds < 0 {
		return errors.New("renew_before_seconds must not be negative")
	}
	if ob.RenewBeforeSeconds == 0 {
		ob.RenewBeforeSeconds = DefaultOpenBaoRenewSec
	}

	return nil
}

func (c *Config) validateSecretBindings(profileName string, bindings []SecretBinding) error {
	if len(bindings) == 0 {
		return nil
	}
	if c.OpenBao == nil || !c.OpenBao.Enabled {
		return fmt.Errorf("profile %q defines secret_bindings, but openbao is not enabled", profileName)
	}

	seenEnv := make(map[string]bool, len(bindings))
	for i := range bindings {
		b := &bindings[i]
		if err := ValidateEnvKey(b.Env); err != nil {
			return fmt.Errorf("profile %q secret_bindings[%d]: %w", profileName, i, err)
		}
		if seenEnv[b.Env] {
			return fmt.Errorf("profile %q secret_bindings[%d]: duplicate env %q", profileName, i, b.Env)
		}
		seenEnv[b.Env] = true

		switch b.Kind {
		case SecretKindKV:
			if b.Role != "" || b.TokenRole != "" || b.TTLSeconds != 0 {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): kv binding must not set role, token_role, or ttl_seconds", profileName, i, b.Env)
			}
			if b.Mount == "" {
				b.Mount = DefaultOpenBaoKVMount
			}
			m, err := cleanOpenBaoPath(b.Mount)
			if err != nil {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s) mount: %w", profileName, i, b.Env, err)
			}
			b.Mount = m
			p, err := cleanOpenBaoPath(b.Path)
			if err != nil {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s) path: %w", profileName, i, b.Env, err)
			}
			b.Path = p
			if strings.TrimSpace(b.Field) == "" {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): kv binding requires field", profileName, i, b.Env)
			}
			if b.Version < 0 {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): version must not be negative", profileName, i, b.Env)
			}

		case SecretKindDatabase:
			if b.Path != "" || b.Version != 0 || b.TokenRole != "" || b.TTLSeconds != 0 {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): database binding must not set path, version, token_role, or ttl_seconds", profileName, i, b.Env)
			}
			if b.Mount == "" {
				b.Mount = DefaultOpenBaoDBMount
			}
			m, err := cleanOpenBaoPath(b.Mount)
			if err != nil {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s) mount: %w", profileName, i, b.Env, err)
			}
			b.Mount = m
			if !validPathSegRe.MatchString(b.Role) {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): invalid database role %q", profileName, i, b.Env, b.Role)
			}
			if b.Field != "username" && b.Field != "password" {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): database field must be \"username\" or \"password\"", profileName, i, b.Env)
			}

		case SecretKindToken:
			if b.Mount != "" || b.Path != "" || b.Field != "" || b.Version != 0 || b.Role != "" {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): token binding must not set mount, path, field, version, or role", profileName, i, b.Env)
			}
			if !validPathSegRe.MatchString(b.TokenRole) {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): invalid token_role %q", profileName, i, b.Env, b.TokenRole)
			}
			if b.TTLSeconds < 0 {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): ttl_seconds must not be negative", profileName, i, b.Env)
			}
			if b.TTLSeconds > c.OpenBao.MaxLeaseSeconds {
				return fmt.Errorf("profile %q secret_bindings[%d] (%s): ttl_seconds %d exceeds openbao.max_lease_seconds %d", profileName, i, b.Env, b.TTLSeconds, c.OpenBao.MaxLeaseSeconds)
			}

		default:
			return fmt.Errorf("profile %q secret_bindings[%d] (%s): unsupported kind %q (must be %q, %q, or %q)", profileName, i, b.Env, b.Kind, SecretKindKV, SecretKindDatabase, SecretKindToken)
		}
	}
	return nil
}

func cleanOpenBaoPath(raw string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.ContainsAny(trimmed, "?#\\") {
		return "", fmt.Errorf("path %q contains invalid characters", raw)
	}
	parts := strings.Split(trimmed, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("path %q contains invalid segment", raw)
		}
	}
	return trimmed, nil
}

// IsValidIdentifier checks workspace IDs, profile names, and cache keys.
func IsValidIdentifier(s string) bool {
	return validNameRe.MatchString(s)
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func pathsOverlap(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	if strings.HasPrefix(a, b+string(os.PathSeparator)) {
		return true
	}
	if strings.HasPrefix(b, a+string(os.PathSeparator)) {
		return true
	}
	return false
}

// SandboxHomeFor returns the host HOME directory bound at /home/sandbox for
// sandbox jobs. When shared_home_dir is configured, every workspace shares the
// sandbox user's real home (gh/git/Nix profiles, tool auth); otherwise the
// workspace-private runtime home is used.
func (c *Config) SandboxHomeFor(workspaceHome string) string {
	if c.SharedHomeDir != "" {
		return c.SharedHomeDir
	}
	return workspaceHome
}

func validateROBindPath(p string, checkProtected func(clean string) error) error {
	if !filepath.IsAbs(p) {
		return fmt.Errorf("path %q must be absolute", p)
	}
	clean := filepath.Clean(p)
	if clean == "/" {
		return errors.New("cannot bind root '/' into sandbox")
	}
	return checkProtected(clean)
}

func (c *Config) validateLSPConfig() error {
	l := c.LSP
	if l.IdleTimeoutSeconds < 0 {
		return errors.New("idle_timeout_seconds must not be negative")
	}
	if l.IdleTimeoutSeconds == 0 {
		l.IdleTimeoutSeconds = DefaultLSPIdleTimeoutSec
	}
	if l.IdleTimeoutSeconds > MaxLSPIdleTimeoutSec {
		return fmt.Errorf("idle_timeout_seconds %d exceeds maximum %d", l.IdleTimeoutSeconds, MaxLSPIdleTimeoutSec)
	}

	if l.MaxSessions < 0 {
		return errors.New("max_sessions must not be negative")
	}
	if l.MaxSessions == 0 {
		l.MaxSessions = DefaultLSPMaxSessions
	}
	if l.MaxSessions > MaxLSPMaxSessions {
		return fmt.Errorf("max_sessions %d exceeds maximum %d", l.MaxSessions, MaxLSPMaxSessions)
	}

	if l.RequestTimeoutSeconds < 0 {
		return errors.New("request_timeout_seconds must not be negative")
	}
	if l.RequestTimeoutSeconds == 0 {
		l.RequestTimeoutSeconds = DefaultLSPRequestTimeoutSec
	}
	if l.RequestTimeoutSeconds > MaxLSPRequestTimeoutSec {
		return fmt.Errorf("request_timeout_seconds %d exceeds maximum %d", l.RequestTimeoutSeconds, MaxLSPRequestTimeoutSec)
	}

	merged := DefaultLSPServers()
	for lang, override := range l.Servers {
		if !IsValidIdentifier(lang) || lang != strings.ToLower(lang) {
			return fmt.Errorf("servers[%q]: invalid language key (must be lowercase identifier)", lang)
		}
		base, isBuiltin := merged[lang]
		if override.Disabled {
			delete(merged, lang)
			continue
		}
		eff := base
		if len(override.Command) > 0 {
			eff.Command = override.Command
		}
		if len(override.Extensions) > 0 {
			eff.Extensions = override.Extensions
		}
		if strings.TrimSpace(override.LanguageID) != "" {
			eff.LanguageID = strings.TrimSpace(override.LanguageID)
		}
		if !isBuiltin && len(eff.Command) == 0 {
			return fmt.Errorf("servers[%q]: command is required for custom language server", lang)
		}
		if !isBuiltin && len(eff.Extensions) == 0 {
			return fmt.Errorf("servers[%q]: extensions are required for custom language server", lang)
		}
		if len(eff.Command) == 0 || strings.TrimSpace(eff.Command[0]) == "" {
			return fmt.Errorf("servers[%q]: command[0] must not be empty", lang)
		}
		for _, arg := range eff.Command {
			if strings.ContainsRune(arg, 0) {
				return fmt.Errorf("servers[%q]: command argument contains null byte", lang)
			}
		}
		normExts := make([]string, 0, len(eff.Extensions))
		for _, ext := range eff.Extensions {
			e := strings.ToLower(strings.TrimSpace(ext))
			if len(e) < 2 || !strings.HasPrefix(e, ".") || strings.ContainsAny(e, "/\\ \t\r\n\x00") || e == ".." {
				return fmt.Errorf("servers[%q]: invalid file extension %q", lang, ext)
			}
			normExts = append(normExts, e)
		}
		eff.Extensions = normExts
		if eff.LanguageID == "" {
			eff.LanguageID = lang
		}
		merged[lang] = eff
	}

	// Reject duplicate extension mappings across enabled servers.
	extOwner := make(map[string]string)
	for lang, srv := range merged {
		for _, ext := range srv.Extensions {
			if prev, dup := extOwner[ext]; dup && prev != lang {
				return fmt.Errorf("extension %q mapped to multiple language servers (%q and %q)", ext, prev, lang)
			}
			extOwner[ext] = lang
		}
	}

	return nil
}
