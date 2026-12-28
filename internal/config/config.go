package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
)

var validNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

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
	BwrapPath                  string                    `json:"bwrap_path,omitempty"`
	PodmanPath                 string                    `json:"podman_path,omitempty"`
	EnablePodman               bool                      `json:"enable_podman,omitempty"`
	ROSystemPaths              []string                  `json:"ro_system_paths,omitempty"`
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
		if err := validateROBindPath(p, c.StateDir, c.TokenFile); err != nil {
			return fmt.Errorf("ro_system_paths: %w", err)
		}
	}

	if len(c.ROEtcFiles) == 0 {
		c.ROEtcFiles = DefaultROEtcFiles()
	}
	for _, p := range c.ROEtcFiles {
		if err := validateROBindPath(p, c.StateDir, c.TokenFile); err != nil {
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
			if err := validateROBindPath(p, c.StateDir, c.TokenFile); err != nil {
				return fmt.Errorf("profile %q extra_ro_paths: %w", name, err)
			}
		}
		for _, cn := range prof.SharedCaches {
			if _, ok := c.SharedCaches[cn]; !ok {
				return fmt.Errorf("profile %q references unknown shared cache %q", name, cn)
			}
		}
		c.Profiles[name] = prof
	}

	return nil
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

func validateROBindPath(p, stateDir, tokenFile string) error {
	if !filepath.IsAbs(p) {
		return fmt.Errorf("path %q must be absolute", p)
	}
	clean := filepath.Clean(p)
	if clean == "/" {
		return errors.New("cannot bind root '/' into sandbox")
	}
	if pathsOverlap(clean, stateDir) {
		return fmt.Errorf("bind path %q overlaps state_dir %q", clean, stateDir)
	}
	if pathsOverlap(clean, tokenFile) {
		return fmt.Errorf("bind path %q overlaps token_file %q", clean, tokenFile)
	}
	return nil
}
