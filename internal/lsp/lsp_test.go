package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/workspace"
)

// TestHelperFakeLSPServer is invoked as a subprocess by tests to act as a realistic JSON-RPC LSP server.
func TestHelperFakeLSPServer(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_LSP") != "1" {
		return
	}
	runFakeLSPServer()
	os.Exit(0)
}

func runFakeLSPServer() {
	br := bufio.NewReader(os.Stdin)
	var writeMu sync.Mutex
	send := func(v any) {
		payload, err := json.Marshal(v)
		if err != nil {
			return
		}
		writeMu.Lock()
		_ = writeMessage(os.Stdout, payload)
		writeMu.Unlock()
	}

	type docEntry struct {
		version int
		text    string
	}
	var docMu sync.Mutex
	docs := make(map[string]*docEntry)
	rootURISeen := ""

	// Emit some stderr chatter to verify bounded stderr drain never blocks.
	fmt.Fprintln(os.Stderr, "fake-lsp: starting up")

	for {
		body, err := readMessage(br, MaxMessageBytes)
		if err != nil {
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}

		// Ignore responses from client (e.g. to our workspace/configuration request).
		if msg.Method == "" {
			continue
		}

		switch msg.Method {
		case "initialize":
			var p struct {
				RootURI string `json:"rootUri"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			rootURISeen = p.RootURI
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result": map[string]any{
					"capabilities": map[string]any{
						"textDocumentSync":        1,
						"hoverProvider":           true,
						"definitionProvider":      true,
						"referencesProvider":      true,
						"documentSymbolProvider":  true,
						"workspaceSymbolProvider": true,
					},
				},
			})

		case "initialized":
			// Exercise server-to-client workspace/configuration request handling.
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      "srv-cfg-1",
				"method":  "workspace/configuration",
				"params": map[string]any{
					"items": []map[string]any{{"section": "python"}},
				},
			})

		case "textDocument/didOpen":
			var p struct {
				TextDocument TextDocumentItem `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			docMu.Lock()
			docs[p.TextDocument.URI] = &docEntry{
				version: p.TextDocument.Version,
				text:    p.TextDocument.Text,
			}
			docMu.Unlock()
			if !strings.Contains(p.TextDocument.Text, "NO_DIAG") {
				diags := []Diagnostic{}
				if strings.Contains(p.TextDocument.Text, "BUG") {
					diags = append(diags, Diagnostic{
						Range:    Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 3}},
						Severity: 1,
						Code:     json.RawMessage(`"E001"`),
						Source:   "fake-lsp",
						Message:  fmt.Sprintf("found BUG (v%d root=%s)", p.TextDocument.Version, rootURISeen),
					})
				}
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "textDocument/publishDiagnostics",
					"params": PublishDiagnosticsParams{
						URI:         p.TextDocument.URI,
						Diagnostics: diags,
					},
				})
			}

		case "textDocument/didChange":
			var p struct {
				TextDocument   VersionedTextDocumentIdentifier `json:"textDocument"`
				ContentChanges []struct {
					Text string `json:"text"`
				} `json:"contentChanges"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			text := ""
			if len(p.ContentChanges) > 0 {
				text = p.ContentChanges[len(p.ContentChanges)-1].Text
			}
			docMu.Lock()
			docs[p.TextDocument.URI] = &docEntry{
				version: p.TextDocument.Version,
				text:    text,
			}
			docMu.Unlock()
			if !strings.Contains(text, "NO_DIAG") {
				diags := []Diagnostic{}
				if strings.Contains(text, "BUG") {
					diags = append(diags, Diagnostic{
						Range:    Range{Start: Position{Line: 1, Character: 2}, End: Position{Line: 1, Character: 5}},
						Severity: 2,
						Code:     json.RawMessage(`42`),
						Source:   "fake-lsp",
						Message:  fmt.Sprintf("updated BUG v%d", p.TextDocument.Version),
					})
				}
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "textDocument/publishDiagnostics",
					"params": PublishDiagnosticsParams{
						URI:         p.TextDocument.URI,
						Diagnostics: diags,
					},
				})
			}

		case "textDocument/hover":
			go func(id json.RawMessage, rawParams json.RawMessage) {
				var p TextDocumentPositionParams
				_ = json.Unmarshal(rawParams, &p)
				docMu.Lock()
				d := docs[p.TextDocument.URI]
				var ver int
				var txt string
				if d != nil {
					ver = d.version
					txt = d.text
				}
				docMu.Unlock()

				if strings.Contains(txt, "CRASH_ME") {
					fmt.Fprintln(os.Stderr, "fake-lsp: simulated crash")
					os.Exit(1)
				}
				if strings.Contains(txt, "SLOW_HOVER") {
					time.Sleep(3 * time.Second)
				}
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result": map[string]any{
						"contents": map[string]any{
							"kind":  "markdown",
							"value": fmt.Sprintf("hover pos=%d:%d ver=%d", p.Position.Line, p.Position.Character, ver),
						},
						"range": Range{
							Start: p.Position,
							End:   Position{Line: p.Position.Line, Character: p.Position.Character + 4},
						},
					},
				})
			}(msg.ID, msg.Params)

		case "textDocument/definition":
			var p TextDocumentPositionParams
			_ = json.Unmarshal(msg.Params, &p)
			// Return one valid workspace URI and two escape URIs that must be filtered out.
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result": []Location{
					{
						URI:   "file:///workspace/lib/defs.py",
						Range: Range{Start: Position{Line: 9, Character: 4}, End: Position{Line: 9, Character: 10}},
					},
					{
						URI:   "file:///etc/passwd",
						Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 4}},
					},
					{
						URI:   "file:///workspace/../outside.py",
						Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 4}},
					},
				},
			})

		case "textDocument/references":
			var p ReferenceParams
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result": []Location{
					{
						URI:   p.TextDocument.URI,
						Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 5}},
					},
					{
						URI:   "file:///workspace/other.py",
						Range: Range{Start: Position{Line: 3, Character: 2}, End: Position{Line: 3, Character: 7}},
					},
					{
						URI:   "file:///var/lib/sandbox-mcp/state/origin-bearer.token",
						Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 1}},
					},
				},
			})

		case "textDocument/documentSymbol":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result": []DocumentSymbol{
					{
						Name:           "MyClass",
						Kind:           5, // class
						Range:          Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 10, Character: 0}},
						SelectionRange: Range{Start: Position{Line: 0, Character: 6}, End: Position{Line: 0, Character: 13}},
						Children: []DocumentSymbol{
							{
								Name:           "run",
								Detail:         "() -> None",
								Kind:           6, // method
								Range:          Range{Start: Position{Line: 2, Character: 4}, End: Position{Line: 4, Character: 0}},
								SelectionRange: Range{Start: Position{Line: 2, Character: 8}, End: Position{Line: 2, Character: 11}},
							},
						},
					},
				},
			})

		case "workspace/symbol":
			var p WorkspaceSymbolParams
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result": []SymbolInformation{
					{
						Name:          "match_" + p.Query,
						Kind:          12, // function
						ContainerName: "pkg",
						Location: Location{
							URI:   "file:///workspace/app.py",
							Range: Range{Start: Position{Line: 4, Character: 0}, End: Position{Line: 4, Character: 10}},
						},
					},
					{
						Name: "secret_escape",
						Kind: 13,
						Location: Location{
							URI:   "file:///etc/shadow",
							Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 1}},
						},
					},
				},
			})

		case "shutdown":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result":  nil,
			})

		case "exit":
			return
		}
	}
}

func fakeLSPLauncher(cfg *config.Config, ws *workspace.Metadata, prof config.ProfileConfig, argv []string) (*exec.Cmd, error) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperFakeLSPServer$")
	cmd.Env = append(os.Environ(), "GO_WANT_FAKE_LSP=1")
	return cmd, nil
}

func setupTestLSPManager(t *testing.T, reqTimeoutSec, idleTimeoutSec int) (*Manager, *workspace.Manager, *config.Config) {
	t.Helper()
	tmp := t.TempDir()
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		EnablePodman:   true,
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {Runtime: config.RuntimeHost},
			"podman":  {Runtime: config.RuntimePodman, Image: "docker.io/library/ubuntu:24.04"},
		},
		LSP: &config.LSPConfig{
			Enabled:               true,
			IdleTimeoutSeconds:    idleTimeoutSec,
			MaxSessions:           4,
			RequestTimeoutSeconds: reqTimeoutSec,
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(cfg, wsMgr, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetLauncher(fakeLSPLauncher)
	t.Cleanup(mgr.Close)
	return mgr, wsMgr, cfg
}

func TestURIConversionAndEscapeRejection(t *testing.T) {
	uri, err := RelPathToURI("src/hello world.py")
	if err != nil {
		t.Fatalf("RelPathToURI: %v", err)
	}
	if uri != "file:///workspace/src/hello%20world.py" {
		t.Fatalf("unexpected URI %q", uri)
	}
	rel, err := URIToRelPath(uri)
	if err != nil {
		t.Fatalf("URIToRelPath: %v", err)
	}
	if rel != "src/hello world.py" {
		t.Fatalf("unexpected rel path %q", rel)
	}

	badRel := []string{"", ".", "..", "../etc/passwd", "/etc/passwd", "a/../../etc/passwd", "a\x00b.py"}
	for _, p := range badRel {
		if _, err := RelPathToURI(p); err == nil {
			t.Fatalf("expected RelPathToURI(%q) to fail", p)
		}
	}

	badURIs := []string{
		"",
		"http://workspace/a.py",
		"file://evil.host/workspace/a.py",
		"file:///etc/passwd",
		"file:///workspace",
		"file:///workspace/",
		"file:///workspace-other/a.py",
		"file:///workspace/../etc/passwd",
		"file:///workspace/%2e%2e/etc/passwd",
		"file:///workspace/a.py?x=1",
		"file:///workspace/a.py#frag",
	}
	for _, u := range badURIs {
		if got, err := URIToRelPath(u); err == nil {
			t.Fatalf("expected URIToRelPath(%q) to fail, got %q", u, got)
		}
	}
}

func TestLSPFullLifecycleAndProtocol(t *testing.T) {
	mgr, wsMgr, _ := setupTestLSPManager(t, 5, 300)
	meta, err := wsMgr.Create("ws1", "default")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wsMgr.WriteFile("ws1", "app.py", "BUG = 1\nprint(BUG)\n", true); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Diagnostics after didOpen -> settled with 1-based range and rootUri verified.
	diagRes, err := mgr.Diagnostics(ctx, "ws1", "app.py", 2)
	if err != nil {
		t.Fatalf("Diagnostics(1): %v", err)
	}
	if diagRes.Status != "settled" || len(diagRes.Diagnostics) != 1 {
		t.Fatalf("unexpected diagnostics: %+v", diagRes)
	}
	d0 := diagRes.Diagnostics[0]
	if d0.Severity != "error" || d0.Code != "E001" || d0.Line != 1 || d0.Character != 1 || !strings.Contains(d0.Message, "root=file:///workspace") {
		t.Fatalf("unexpected diagnostic item: %+v", d0)
	}

	// 2. Modify file on disk -> didChange resync sends version 2 and updates diagnostics.
	if _, err := wsMgr.WriteFile("ws1", "app.py", "x = 1\n  BUG\n", true); err != nil {
		t.Fatal(err)
	}
	diagRes2, err := mgr.Diagnostics(ctx, "ws1", "app.py", 2)
	if err != nil {
		t.Fatalf("Diagnostics(2): %v", err)
	}
	if diagRes2.Status != "settled" || len(diagRes2.Diagnostics) != 1 {
		t.Fatalf("unexpected updated diagnostics: %+v", diagRes2)
	}
	d1 := diagRes2.Diagnostics[0]
	if d1.Severity != "warning" || d1.Code != "42" || d1.Line != 2 || d1.Character != 3 || !strings.Contains(d1.Message, "v2") {
		t.Fatalf("unexpected updated diagnostic item: %+v", d1)
	}

	// 3. Pending diagnostics when server doesn't publish within bounded wait_seconds.
	if _, err := wsMgr.WriteFile("ws1", "quiet.py", "NO_DIAG = True\n", true); err != nil {
		t.Fatal(err)
	}
	pendingRes, err := mgr.Diagnostics(ctx, "ws1", "quiet.py", 1)
	if err != nil {
		t.Fatalf("Diagnostics(pending): %v", err)
	}
	if pendingRes.Status != "pending" {
		t.Fatalf("expected status=pending, got %+v", pendingRes)
	}

	// 4. Hover verifies 1-based -> 0-based -> 1-based conversion and current doc version.
	hoverRes, err := mgr.Hover(ctx, "ws1", "app.py", 2, 3)
	if err != nil {
		t.Fatalf("Hover: %v", err)
	}
	if !hoverRes.Found || !strings.Contains(hoverRes.Contents, "pos=1:2 ver=2") {
		t.Fatalf("unexpected hover result: %+v", hoverRes)
	}
	if hoverRes.Range == nil || hoverRes.Range.StartLine != 2 || hoverRes.Range.StartCharacter != 3 {
		t.Fatalf("unexpected hover range: %+v", hoverRes.Range)
	}

	// 5. Definition filters out outside-workspace escape URIs and converts to 1-based.
	defRes, err := mgr.Definition(ctx, "ws1", "app.py", 2, 3)
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	if len(defRes.Locations) != 1 || defRes.Locations[0].Path != "lib/defs.py" || defRes.Locations[0].Line != 10 || defRes.Locations[0].Character != 5 {
		t.Fatalf("unexpected definition locations (escapes must be rejected): %+v", defRes.Locations)
	}

	// 6. References filters out outside-workspace escape URIs.
	refRes, err := mgr.References(ctx, "ws1", "app.py", 2, 3)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if len(refRes.Locations) != 2 {
		t.Fatalf("expected 2 in-workspace references, got %+v", refRes.Locations)
	}
	for _, loc := range refRes.Locations {
		if strings.Contains(loc.Path, "origin-bearer") || strings.HasPrefix(loc.Path, "/") {
			t.Fatalf("outside-workspace reference leaked: %+v", loc)
		}
	}

	// 7. Document symbols (hierarchical flattening) and workspace symbols (escape filtered).
	docSyms, err := mgr.Symbols(ctx, "ws1", "app.py", "")
	if err != nil {
		t.Fatalf("Symbols(doc): %v", err)
	}
	if len(docSyms.Symbols) != 2 || docSyms.Symbols[0].Name != "MyClass" || docSyms.Symbols[1].Name != "run" || docSyms.Symbols[1].ContainerName != "MyClass" {
		t.Fatalf("unexpected document symbols: %+v", docSyms.Symbols)
	}

	wsSyms, err := mgr.Symbols(ctx, "ws1", "", "foo")
	if err != nil {
		t.Fatalf("Symbols(workspace): %v", err)
	}
	if len(wsSyms.Symbols) != 1 || wsSyms.Symbols[0].Name != "match_foo" || wsSyms.Symbols[0].Path != "app.py" || wsSyms.Symbols[0].Line != 5 {
		t.Fatalf("unexpected workspace symbols (escapes must be rejected): %+v", wsSyms.Symbols)
	}

	// 8. Concurrent requests with -race.
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			h, err := mgr.Hover(ctx, "ws1", "app.py", 1, n+1)
			if err != nil {
				errs <- err
				return
			}
			want := fmt.Sprintf("pos=0:%d", n)
			if !strings.Contains(h.Contents, want) {
				errs <- fmt.Errorf("expected %q in hover %q", want, h.Contents)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent hover failed: %v", err)
	}

	// 9. Path traversal and symlink rejection.
	if _, err := mgr.Hover(ctx, "ws1", "../etc/passwd", 1, 1); err == nil {
		t.Fatal("expected traversal rejection")
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(meta.WorkDir, "link.py")); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Hover(ctx, "ws1", "link.py", 1, 1); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}

	// 10. Server crash and automatic restart on subsequent call.
	if _, err := wsMgr.WriteFile("ws1", "crash.py", "CRASH_ME = 1\n", true); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Hover(ctx, "ws1", "crash.py", 1, 1); err == nil {
		t.Fatal("expected error when fake LSP crashes")
	}
	// Next call on app.py must lazily restart the server and re-open at version 1.
	hoverAfterCrash, err := mgr.Hover(ctx, "ws1", "app.py", 1, 1)
	if err != nil {
		t.Fatalf("Hover after crash restart failed: %v", err)
	}
	if !hoverAfterCrash.Found || !strings.Contains(hoverAfterCrash.Contents, "ver=1") {
		t.Fatalf("expected fresh session with ver=1 after restart, got %+v", hoverAfterCrash)
	}

	// 11. Podman-runtime workspace returns clear unsupported error.
	if _, err := wsMgr.Create("pod-ws", "podman"); err != nil {
		t.Fatal(err)
	}
	if _, err := wsMgr.WriteFile("pod-ws", "app.py", "x = 1\n", true); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Hover(ctx, "pod-ws", "app.py", 1, 1); err == nil || !strings.Contains(err.Error(), "host-runtime") {
		t.Fatalf("expected host-runtime unsupported error for podman workspace, got %v", err)
	}
}

func TestLSPRequestTimeout(t *testing.T) {
	mgr, wsMgr, _ := setupTestLSPManager(t, 1, 300)
	if _, err := wsMgr.Create("ws-slow", "default"); err != nil {
		t.Fatal(err)
	}
	if _, err := wsMgr.WriteFile("ws-slow", "slow.py", "SLOW_HOVER = 1\n", true); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := mgr.Hover(context.Background(), "ws-slow", "slow.py", 1, 1)
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("expected deadline exceeded timeout error, got %v", err)
	}
	if time.Since(start) > 2500*time.Millisecond {
		t.Fatalf("timeout took too long: %v", time.Since(start))
	}
}
