package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braccae/code-sandbox/internal/config"
)

func newTestWorkspaceManager(t *testing.T) (*Manager, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		DefaultProfile: "default",
		MaxReadBytes:   16, // Small cap to test truncation easily.
		MaxWriteBytes:  4096,
		Profiles: map[string]config.ProfileConfig{
			"default": {Runtime: config.RuntimeHost},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatalf("config validate: %v", err)
	}
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return mgr, tmp
}

func TestWorkspaceLifecycleAndFileTools(t *testing.T) {
	mgr, _ := newTestWorkspaceManager(t)

	// Invalid workspace names rejected.
	for _, bad := range []string{"", "../evil", "a/b", ".hidden"} {
		if _, err := mgr.Create(bad, ""); err == nil {
			t.Fatalf("expected error for bad workspace name %q", bad)
		}
	}

	meta, err := mgr.Create("demo-ws", "default")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if meta.Name != "demo-ws" {
		t.Fatalf("unexpected name %q", meta.Name)
	}

	// Duplicate rejected.
	if _, err := mgr.Create("demo-ws", "default"); err == nil {
		t.Fatal("expected duplicate workspace error")
	}

	list, err := mgr.List()
	if err != nil || len(list) != 1 || list[0].Name != "demo-ws" {
		t.Fatalf("List: %v, %+v", err, list)
	}

	// Write & read with offset/truncation.
	if _, err := mgr.WriteFile("demo-ws", "src/hello.txt", "0123456789abcdefghij", true); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	r1, err := mgr.ReadFile("demo-ws", "src/hello.txt", 0, 10)
	if err != nil {
		t.Fatalf("ReadFile 1: %v", err)
	}
	if r1.Content != "0123456789" || !r1.Truncated || r1.EOF || r1.NextOffset != 10 {
		t.Fatalf("unexpected r1: %+v", r1)
	}
	r2, err := mgr.ReadFile("demo-ws", "src/hello.txt", r1.NextOffset, 16)
	if err != nil {
		t.Fatalf("ReadFile 2: %v", err)
	}
	if r2.Content != "abcdefghij" || r2.Truncated || !r2.EOF {
		t.Fatalf("unexpected r2: %+v", r2)
	}

	// ApplyPatch with edits.
	if _, err := mgr.ApplyPatch("demo-ws", "src/hello.txt", []TextEdit{
		{OldText: "0123456789", NewText: "HELLO_"},
	}, ""); err != nil {
		t.Fatalf("ApplyPatch edits: %v", err)
	}
	r3, err := mgr.ReadFile("demo-ws", "src/hello.txt", 0, 16)
	if err != nil || r3.Content != "HELLO_abcdefghij" {
		t.Fatalf("after edits: %v, %+v", err, r3)
	}

	// ApplyPatch with unified diff.
	if _, err := mgr.WriteFile("demo-ws", "src/app.py", "line1\nline2\nline3\n", true); err != nil {
		t.Fatal(err)
	}
	diff := "--- a/src/app.py\n+++ b/src/app.py\n@@ -1,3 +1,3 @@\n line1\n-line2\n+line2_patched\n line3\n"
	if _, err := mgr.ApplyPatch("demo-ws", "src/app.py", nil, diff); err != nil {
		t.Fatalf("ApplyPatch unified diff: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(meta.WorkDir, "src/app.py"))
	if err != nil || string(data) != "line1\nline2_patched\nline3\n" {
		t.Fatalf("after unified diff: %v, %q", err, string(data))
	}

	// SearchFiles.
	sr, err := mgr.SearchFiles("demo-ws", "line2_patched", "", "*.py", false, true, 10)
	if err != nil {
		t.Fatalf("SearchFiles: %v", err)
	}
	if len(sr.Matches) != 1 || sr.Matches[0].Path != "src/app.py" || sr.Matches[0].Line != 2 {
		t.Fatalf("unexpected search result: %+v", sr)
	}
}

func TestPathTraversalAndSymlinkEscapeRejected(t *testing.T) {
	mgr, tmp := newTestWorkspaceManager(t)
	meta, err := mgr.Create("sec-ws", "default")
	if err != nil {
		t.Fatal(err)
	}

	// Create an outside secret file.
	secretPath := filepath.Join(tmp, "outside-secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP_SECRET_OUTSIDE\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Path traversal attempts.
	for _, bad := range []string{"../outside-secret.txt", "../../etc/passwd", "/etc/passwd", "sub/../../outside-secret.txt", "a\x00b"} {
		if _, err := mgr.ReadFile("sec-ws", bad, 0, 100); err == nil {
			t.Fatalf("ReadFile should reject %q", bad)
		}
		if _, err := mgr.WriteFile("sec-ws", bad, "x", true); err == nil {
			t.Fatalf("WriteFile should reject %q", bad)
		}
	}

	// Symlink escape inside workspace pointing to outside secret.
	escapeLink := filepath.Join(meta.WorkDir, "escape.txt")
	if err := os.Symlink(secretPath, escapeLink); err != nil {
		t.Fatal(err)
	}

	// Also symlinked directory pointing outside.
	escapeDirLink := filepath.Join(meta.WorkDir, "escapedir")
	if err := os.Symlink(tmp, escapeDirLink); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.ReadFile("sec-ws", "escape.txt", 0, 100); err == nil {
		t.Fatal("ReadFile must reject symlink escaping workspace")
	}
	if _, err := mgr.ReadFile("sec-ws", "escapedir/outside-secret.txt", 0, 100); err == nil {
		t.Fatal("ReadFile must reject directory symlink escaping workspace")
	}
	if _, err := mgr.WriteFile("sec-ws", "escape.txt", "overwrite", false); err == nil {
		t.Fatal("WriteFile must reject writing through symlink")
	}
	if _, err := mgr.WriteFile("sec-ws", "escapedir/pwned.txt", "pwned", true); err == nil {
		t.Fatal("WriteFile must reject writing through directory symlink escape")
	}
	if _, err := mgr.ApplyPatch("sec-ws", "escape.txt", []TextEdit{{OldText: "TOP", NewText: "NO"}}, ""); err == nil {
		t.Fatal("ApplyPatch must reject symlink")
	}

	// SearchFiles must not leak outside secret through symlink.
	sr, err := mgr.SearchFiles("sec-ws", "TOP_SECRET_OUTSIDE", "", "", false, true, 10)
	if err != nil {
		t.Fatalf("SearchFiles: %v", err)
	}
	if len(sr.Matches) != 0 {
		t.Fatalf("SearchFiles leaked outside file via symlink: %+v", sr.Matches)
	}

	// Verify outside secret was untouched.
	got, err := os.ReadFile(secretPath)
	if err != nil || !strings.Contains(string(got), "TOP_SECRET_OUTSIDE") {
		t.Fatalf("outside secret was modified!")
	}
}
