package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/braccae/code-sandbox/internal/config"
)

// Metadata is persisted under state_dir/workspaces/<name>.json.
type Metadata struct {
	Name      string `json:"name"`
	Profile   string `json:"profile"`
	CreatedAt string `json:"created_at"`
	WorkDir   string `json:"work_dir"`
	HomeDir   string `json:"home_dir"`
	TmpDir    string `json:"tmp_dir"`
}

// Summary is the public workspace representation returned to MCP clients (no host paths leaked).
type Summary struct {
	Name      string `json:"name"`
	Profile   string `json:"profile"`
	Runtime   string `json:"runtime"`
	CreatedAt string `json:"created_at"`
}

// Manager manages workspace lifecycle, metadata persistence, and safe file access.
type Manager struct {
	cfg     *config.Config
	metaDir string
	mu      sync.Mutex
}

// NewManager initializes the workspace manager and ensures required directories exist.
func NewManager(cfg *config.Config) (*Manager, error) {
	metaDir := filepath.Join(cfg.StateDir, "workspaces")
	for _, dir := range []string{cfg.StateDir, metaDir, cfg.WorkspacesDir, cfg.CacheDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create dir %q: %w", dir, err)
		}
	}
	for _, sc := range cfg.SharedCaches {
		cachePath := filepath.Join(cfg.CacheDir, sc.Subdir)
		if err := os.MkdirAll(cachePath, 0o700); err != nil {
			return nil, fmt.Errorf("create shared cache dir %q: %w", cachePath, err)
		}
	}
	return &Manager{
		cfg:     cfg,
		metaDir: metaDir,
	}, nil
}

// Create creates a new workspace with per-workspace work, home, and tmp directories.
func (m *Manager) Create(name, profile string) (*Metadata, error) {
	if !config.IsValidIdentifier(name) {
		return nil, fmt.Errorf("invalid workspace name %q: must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$", name)
	}
	if profile == "" {
		profile = m.cfg.DefaultProfile
	}
	if _, ok := m.cfg.Profiles[profile]; !ok {
		return nil, fmt.Errorf("unknown profile %q", profile)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	metaPath := m.metaPath(name)
	if _, err := os.Stat(metaPath); err == nil {
		return nil, fmt.Errorf("workspace %q already exists", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("check workspace %q: %w", name, err)
	}

	wsBase := filepath.Join(m.cfg.WorkspacesDir, name)
	workDir := filepath.Join(wsBase, "work")
	homeDir := filepath.Join(wsBase, "home")
	tmpDir := filepath.Join(wsBase, "tmp")

	for _, dir := range []string{wsBase, workDir, homeDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create workspace directory: %w", err)
		}
	}

	meta := &Metadata{
		Name:      name,
		Profile:   profile,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		WorkDir:   workDir,
		HomeDir:   homeDir,
		TmpDir:    tmpDir,
	}
	if err := writeJSONAtomic(metaPath, meta); err != nil {
		return nil, fmt.Errorf("write workspace metadata: %w", err)
	}
	return meta, nil
}

// Get loads and validates an existing workspace by name.
func (m *Manager) Get(name string) (*Metadata, config.ProfileConfig, error) {
	if !config.IsValidIdentifier(name) {
		return nil, config.ProfileConfig{}, fmt.Errorf("invalid workspace name %q", name)
	}
	data, err := os.ReadFile(m.metaPath(name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, config.ProfileConfig{}, fmt.Errorf("workspace %q not found", name)
		}
		return nil, config.ProfileConfig{}, fmt.Errorf("read workspace %q: %w", name, err)
	}
	var meta Metadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, config.ProfileConfig{}, fmt.Errorf("corrupt workspace metadata %q: %w", name, err)
	}
	// Verify stored paths still reside under configured WorkspacesDir.
	expectedBase := filepath.Join(m.cfg.WorkspacesDir, name)
	if meta.WorkDir != filepath.Join(expectedBase, "work") ||
		meta.HomeDir != filepath.Join(expectedBase, "home") ||
		meta.TmpDir != filepath.Join(expectedBase, "tmp") {
		return nil, config.ProfileConfig{}, fmt.Errorf("workspace %q paths do not match configured workspaces_dir", name)
	}
	prof, ok := m.cfg.Profiles[meta.Profile]
	if !ok {
		return nil, config.ProfileConfig{}, fmt.Errorf("workspace %q references unconfigured profile %q", name, meta.Profile)
	}
	return &meta, prof, nil
}

// List returns all registered workspaces sorted by name.
func (m *Manager) List() ([]Summary, error) {
	entries, err := os.ReadDir(m.metaDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read workspaces dir: %w", err)
	}
	var out []Summary
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.metaDir, entry.Name()))
		if err != nil {
			continue
		}
		var meta Metadata
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}
		runtime := ""
		if prof, ok := m.cfg.Profiles[meta.Profile]; ok {
			runtime = prof.Runtime
		}
		out = append(out, Summary{
			Name:      meta.Name,
			Profile:   meta.Profile,
			Runtime:   runtime,
			CreatedAt: meta.CreatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// SummaryOf converts internal metadata to public Summary.
func (m *Manager) SummaryOf(meta *Metadata) Summary {
	runtime := ""
	if prof, ok := m.cfg.Profiles[meta.Profile]; ok {
		runtime = prof.Runtime
	}
	return Summary{
		Name:      meta.Name,
		Profile:   meta.Profile,
		Runtime:   runtime,
		CreatedAt: meta.CreatedAt,
	}
}

func (m *Manager) metaPath(name string) string {
	return filepath.Join(m.metaDir, name+".json")
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
