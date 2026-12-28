package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/braccae/code-sandbox/internal/config"
)

func TestAdminCLIWorkflow(t *testing.T) {
	tmp := t.TempDir()
	tokenPath := filepath.Join(tmp, "state", "origin.token")
	if err := cmdTokenGen([]string{"--out", tokenPath}); err != nil {
		t.Fatalf("cmdTokenGen: %v", err)
	}

	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      tokenPath,
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {Runtime: config.RuntimeHost},
		},
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := cmdValidateConfig([]string{"--config", cfgPath}); err != nil {
		t.Fatalf("cmdValidateConfig: %v", err)
	}

	// Create a valid archive and import it into workspace "proj1".
	goodArchive := filepath.Join(tmp, "good.tar.gz")
	writeTarGz(t, goodArchive, []tarEntry{
		{name: "README.md", body: "hello import\n", typ: tar.TypeReg},
		{name: "src/main.txt", body: "code\n", typ: tar.TypeReg},
	})
	if err := cmdWorkspaceImport([]string{"--config", cfgPath, "--workspace", "proj1", "--in", goodArchive}); err != nil {
		t.Fatalf("cmdWorkspaceImport: %v", err)
	}

	// Export "proj1" and re-import into "proj2".
	exported := filepath.Join(tmp, "exported.tar.gz")
	if err := cmdWorkspaceExport([]string{"--config", cfgPath, "--workspace", "proj1", "--out", exported}); err != nil {
		t.Fatalf("cmdWorkspaceExport: %v", err)
	}
	if err := cmdWorkspaceImport([]string{"--config", cfgPath, "--workspace", "proj2", "--in", exported}); err != nil {
		t.Fatalf("cmdWorkspaceImport(proj2): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cfg.WorkspacesDir, "proj2", "work", "src", "main.txt"))
	if err != nil || string(got) != "code\n" {
		t.Fatalf("imported content mismatch: %v, %q", err, string(got))
	}

	// Archive with path traversal must be rejected.
	evilArchive := filepath.Join(tmp, "evil.tar.gz")
	writeTarGz(t, evilArchive, []tarEntry{
		{name: "../escape.txt", body: "bad\n", typ: tar.TypeReg},
	})
	if err := cmdWorkspaceImport([]string{"--config", cfgPath, "--workspace", "proj2", "--in", evilArchive}); err == nil {
		t.Fatal("expected error importing traversal archive")
	}
}

type tarEntry struct {
	name string
	body string
	typ  byte
}

func writeTarGz(t *testing.T, outPath string, entries []tarEntry) {
	t.Helper()
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Typeflag: e.typ,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
}
