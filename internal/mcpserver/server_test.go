package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braccae/code-sandbox/internal/audit"
	"github.com/braccae/code-sandbox/internal/auth"
	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/jobs"
	"github.com/braccae/code-sandbox/internal/lsp"
	"github.com/braccae/code-sandbox/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (rt *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+rt.token)
	return rt.base.RoundTrip(clone)
}

func TestMCPServerAuthAndToolFlow(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tok, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(stateDir, "origin.token")
	if err := os.WriteFile(tokenFile, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      tokenFile,
		StateDir:       stateDir,
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		JSONResponse:   true,
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {Runtime: config.RuntimeHost},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
	auditor, err := audit.NewLogger(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	jobMgr, err := jobs.NewManager(cfg, wsMgr)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, tok, wsMgr, jobMgr, auditor, nil)
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated POST /mcp must be rejected with 401.
	resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 2. Authenticated MCP client connects via Streamable HTTP.
	httpClient := &http.Client{
		Transport: &bearerRoundTripper{token: tok, base: http.DefaultTransport},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	ctx := context.Background()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("MCP Connect: %v", err)
	}
	defer session.Close()

	// 3. Verify all 10 required tools are registered with input schemas.
	toolsRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	gotTools := make(map[string]bool)
	for _, tool := range toolsRes.Tools {
		gotTools[tool.Name] = true
		if tool.InputSchema == nil {
			t.Fatalf("tool %q missing InputSchema", tool.Name)
		}
		assertStringSchemaTypes(t, tool.Name, tool.InputSchema)
	}
	requiredTools := []string{
		"workspace_create", "workspace_list",
		"read_file", "write_file", "apply_patch", "search_files",
		"run_command", "job_get", "job_cancel", "job_list",
	}
	for _, name := range requiredTools {
		if !gotTools[name] {
			t.Fatalf("missing required tool %q", name)
		}
	}
	for _, lspTool := range []string{"lsp_diagnostics", "lsp_hover", "lsp_definition", "lsp_references", "lsp_symbols"} {
		if gotTools[lspTool] {
			t.Fatalf("LSP tool %q must not be registered when LSP is disabled", lspTool)
		}
	}

	// 4. Exercise workspace + file tools over MCP.
	callTool := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      name,
			Arguments: args,
		})
		if err != nil {
			t.Fatalf("CallTool(%s): %v", name, err)
		}
		if res.IsError {
			t.Fatalf("CallTool(%s) returned tool error: %+v", name, res.Content)
		}
		return res
	}

	callTool("workspace_create", map[string]any{"name": "mcp-ws", "profile": "default"})
	callTool("write_file", map[string]any{"workspace": "mcp-ws", "path": "hello.txt", "content": "hello sandbox\n"})
	callTool("apply_patch", map[string]any{
		"workspace": "mcp-ws",
		"path":      "hello.txt",
		"edits":     []map[string]any{{"old_text": "hello", "new_text": "hi"}},
	})
	readRes := callTool("read_file", map[string]any{"workspace": "mcp-ws", "path": "hello.txt"})
	rawJSON, _ := json.Marshal(readRes.StructuredContent)
	if !strings.Contains(string(rawJSON), "hi sandbox") {
		t.Fatalf("unexpected read_file structured content: %s", string(rawJSON))
	}

	// 5. Verify audit.jsonl recorded the operations.
	auditData, err := os.ReadFile(filepath.Join(cfg.StateDir, "audit.jsonl"))
	if err != nil {
		t.Fatalf("read audit.jsonl: %v", err)
	}
	for _, action := range []string{"workspace_create", "write_file", "read_file"} {
		if !strings.Contains(string(auditData), `"action":"`+action+`"`) {
			t.Fatalf("audit.jsonl missing %q:\n%s", action, string(auditData))
		}
	}
}

func TestMCPServerLSPToolsRegistrationAndAnnotations(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tok, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(stateDir, "origin.token")
	if err := os.WriteFile(tokenFile, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      tokenFile,
		StateDir:       stateDir,
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		JSONResponse:   true,
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {Runtime: config.RuntimeHost},
		},
		LSP: &config.LSPConfig{
			Enabled: true,
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
	auditor, err := audit.NewLogger(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	jobMgr, err := jobs.NewManager(cfg, wsMgr)
	if err != nil {
		t.Fatal(err)
	}
	lspMgr, err := lsp.NewManager(cfg, wsMgr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lspMgr.Close()
	lspMgr.SetLauncher(func(_ *config.Config, _ *workspace.Metadata, _ config.ProfileConfig, _ []string) (*exec.Cmd, error) {
		return nil, os.ErrNotExist
	})

	srv, err := New(cfg, tok, wsMgr, jobMgr, auditor, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetLSPManager(lspMgr)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	httpClient := &http.Client{
		Transport: &bearerRoundTripper{token: tok, base: http.DefaultTransport},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	ctx := context.Background()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("MCP Connect: %v", err)
	}
	defer session.Close()

	toolsRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	byName := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"lsp_diagnostics", "lsp_hover", "lsp_definition", "lsp_references", "lsp_symbols"} {
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("missing LSP tool %q", name)
		}
		if tool.InputSchema == nil {
			t.Fatalf("LSP tool %q missing InputSchema", name)
		}
		assertStringSchemaTypes(t, name, tool.InputSchema)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("LSP tool %q must declare ReadOnlyHint=true, got %+v", name, tool.Annotations)
		}
	}
}

// assertStringSchemaTypes guards against nullable JSON Schema type arrays and
// non-string type values. Gemini's function-calling schema validator drops any
// tool whose inputSchema contains something like {"type":["null","array"]}.
func assertStringSchemaTypes(t *testing.T, toolName string, schema any) {
	t.Helper()
	raw, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema for %s: %v", toolName, err)
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal schema for %s: %v", toolName, err)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if typ, ok := x["type"]; ok {
				if _, ok := typ.(string); !ok {
					t.Errorf("tool %s schema %s has non-string type %#v", toolName, path, typ)
				}
			}
			for k, child := range x {
				walk(path+"."+k, child)
			}
		case []any:
			for _, child := range x {
				walk(path+"[]", child)
			}
		}
	}
	walk("$", root)
}
