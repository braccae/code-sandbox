package mcpserver

import (
	"context"
	"log/slog"
	"net/http"
	"sort"

	"github.com/braccae/code-sandbox/internal/audit"
	"github.com/braccae/code-sandbox/internal/auth"
	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/jobs"
	"github.com/braccae/code-sandbox/internal/lsp"
	"github.com/braccae/code-sandbox/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server wires the MCP tools, stateless Streamable HTTP handler, and bearer auth middleware.
type Server struct {
	cfg      *config.Config
	wsMgr    *workspace.Manager
	jobMgr   *jobs.Manager
	lspMgr   *lsp.Manager
	auditor  *audit.Logger
	mcpSrv   *mcp.Server
	httpHdlr http.Handler
}

// New constructs the MCP server and its authenticated HTTP handler.
func New(cfg *config.Config, token string, wsMgr *workspace.Manager, jobMgr *jobs.Manager, auditor *audit.Logger, logger *slog.Logger) (*Server, error) {
	authMW, err := auth.NewMiddleware(token, cfg.AllowedHosts)
	if err != nil {
		return nil, err
	}

	mcpSrv := mcp.NewServer(&mcp.Implementation{
		Name:    "sandbox-mcp",
		Version: "0.1.0",
	}, nil)

	s := &Server{
		cfg:     cfg,
		wsMgr:   wsMgr,
		jobMgr:  jobMgr,
		auditor: auditor,
		mcpSrv:  mcpSrv,
	}
	s.registerTools()

	disableLocalhost := true
	if cfg.DisableLocalhostProtection != nil {
		disableLocalhost = *cfg.DisableLocalhostProtection
	}

	streamHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return s.mcpSrv
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               cfg.JSONResponse,
		Logger:                     logger,
		DisableLocalhostProtection: disableLocalhost,
	})

	mux := http.NewServeMux()
	mux.Handle("/mcp", streamHandler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})

	// Every request on every route requires the high-entropy origin bearer token.
	s.httpHdlr = authMW.Wrap(mux)
	return s, nil
}

// Handler returns the authenticated HTTP handler serving /mcp and /healthz.
func (s *Server) Handler() http.Handler {
	return s.httpHdlr
}

// SetLSPManager attaches an enabled LSP manager and registers the read-only LSP MCP tools.
func (s *Server) SetLSPManager(lspMgr *lsp.Manager) {
	if lspMgr == nil {
		return
	}
	s.lspMgr = lspMgr
	s.registerLSPTools()
}

// --- Tool Input/Output Schemas ---

type WorkspaceCreateInput struct {
	Name    string `json:"name" jsonschema:"Workspace identifier (alphanumeric, dot, underscore, hyphen; max 64 chars)"`
	Profile string `json:"profile,omitempty" jsonschema:"Admin-configured profile name (defaults to server default_profile)"`
}

type WorkspaceCreateOutput struct {
	Workspace workspace.Summary `json:"workspace"`
}

type WorkspaceListInput struct{}

type ProfileSummary struct {
	Name        string `json:"name"`
	Runtime     string `json:"runtime"`
	Description string `json:"description,omitempty"`
}

type WorkspaceListOutput struct {
	Workspaces     []workspace.Summary `json:"workspaces"`
	Profiles       []ProfileSummary    `json:"profiles"`
	DefaultProfile string              `json:"default_profile"`
}

type ReadFileInput struct {
	Workspace string `json:"workspace" jsonschema:"Target workspace name"`
	Path      string `json:"path" jsonschema:"Relative file path inside workspace"`
	Offset    int64  `json:"offset,omitempty" jsonschema:"Byte offset to start reading from (default 0)"`
	Limit     int64  `json:"limit,omitempty" jsonschema:"Maximum bytes to read (capped by server max_read_bytes)"`
}

type WriteFileInput struct {
	Workspace  string `json:"workspace" jsonschema:"Target workspace name"`
	Path       string `json:"path" jsonschema:"Relative file path inside workspace"`
	Content    string `json:"content" jsonschema:"UTF-8 file content to write"`
	CreateDirs *bool  `json:"create_dirs,omitempty" jsonschema:"Create missing parent directories (default true)"`
}

type ApplyPatchInput struct {
	Workspace   string               `json:"workspace" jsonschema:"Target workspace name"`
	Path        string               `json:"path" jsonschema:"Relative file path inside workspace"`
	Edits       []workspace.TextEdit `json:"edits,omitempty" jsonschema:"List of exact old_text -> new_text replacements"`
	UnifiedDiff string               `json:"unified_diff,omitempty" jsonschema:"Standard unified diff to apply to the file (alternative to edits)"`
}

type SearchFilesInput struct {
	Workspace     string `json:"workspace" jsonschema:"Target workspace name"`
	Query         string `json:"query" jsonschema:"Search string or regular expression"`
	Path          string `json:"path,omitempty" jsonschema:"Relative subdirectory to search (default workspace root)"`
	Glob          string `json:"glob,omitempty" jsonschema:"Optional filename glob filter (e.g. *.go, *.py)"`
	IsRegex       bool   `json:"is_regex,omitempty" jsonschema:"Treat query as a regular expression"`
	CaseSensitive bool   `json:"case_sensitive,omitempty" jsonschema:"Case-sensitive matching (default false)"`
	MaxMatches    int    `json:"max_matches,omitempty" jsonschema:"Maximum matches to return (capped by server config)"`
}

// EnvVar is one environment entry for run_command. A list of name/value
// objects is used instead of a map because Gemini's function-calling schema
// parser rejects free-form objects with no "properties" entries.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type RunCommandInput struct {
	Workspace      string   `json:"workspace" jsonschema:"Target workspace name"`
	Command        string   `json:"command,omitempty" jsonschema:"Shell command string executed via /bin/sh -c inside sandbox"`
	Argv           []string `json:"argv,omitempty" jsonschema:"Direct executable argv executed inside sandbox (alternative to command)"`
	Workdir        string   `json:"workdir,omitempty" jsonschema:"Optional relative subdirectory inside workspace"`
	Env            []EnvVar `json:"env,omitempty" jsonschema:"Optional safe environment variables to pass to the command"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" jsonschema:"Job timeout in seconds (bounded by profile max_job_timeout_seconds)"`
	IdempotencyKey string   `json:"idempotency_key,omitempty" jsonschema:"Optional idempotency key to prevent duplicate job starts on retry"`
}

// Gemini-compatible input schemas for tools whose reflected Go schema would use
// nullable type arrays (["null","array"]) or a free-form map. Gemini drops such
// tools, so the wire schema is pinned to plain JSON Schema types while the Go
// handlers still decode into the typed structs above.
func writeFileInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"workspace":   map[string]any{"type": "string", "description": "Target workspace name"},
			"path":        map[string]any{"type": "string", "description": "Relative file path inside workspace"},
			"content":     map[string]any{"type": "string", "description": "UTF-8 file content to write"},
			"create_dirs": map[string]any{"type": "boolean", "description": "Create missing parent directories (default true)"},
		},
		"required":             []string{"workspace", "path", "content"},
		"additionalProperties": false,
	}
}

func applyPatchInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"workspace": map[string]any{"type": "string", "description": "Target workspace name"},
			"path":      map[string]any{"type": "string", "description": "Relative file path inside workspace"},
			"edits": map[string]any{
				"type":        "array",
				"description": "List of exact old_text -> new_text replacements",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"old_text":    map[string]any{"type": "string"},
						"new_text":    map[string]any{"type": "string"},
						"replace_all": map[string]any{"type": "boolean"},
					},
					"required":             []string{"old_text", "new_text"},
					"additionalProperties": false,
				},
			},
			"unified_diff": map[string]any{"type": "string", "description": "Standard unified diff to apply to the file (alternative to edits)"},
		},
		"required":             []string{"workspace", "path"},
		"additionalProperties": false,
	}
}

func runCommandInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"workspace": map[string]any{"type": "string", "description": "Target workspace name"},
			"command":   map[string]any{"type": "string", "description": "Shell command string executed via /bin/sh -c inside sandbox"},
			"argv": map[string]any{
				"type":        "array",
				"description": "Direct executable argv executed inside sandbox (alternative to command)",
				"items":       map[string]any{"type": "string"},
			},
			"workdir": map[string]any{"type": "string", "description": "Optional relative subdirectory inside workspace"},
			"env": map[string]any{
				"type":        "array",
				"description": "Optional safe environment variables as name/value objects",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":  map[string]any{"type": "string"},
						"value": map[string]any{"type": "string"},
					},
					"required":             []string{"name", "value"},
					"additionalProperties": false,
				},
			},
			"timeout_seconds": map[string]any{"type": "integer", "description": "Job timeout in seconds (bounded by profile max_job_timeout_seconds)"},
			"idempotency_key": map[string]any{"type": "string", "description": "Optional idempotency key to prevent duplicate job starts on retry"},
		},
		"required":             []string{"workspace"},
		"additionalProperties": false,
	}
}

type RunCommandOutput struct {
	JobID     string `json:"job_id"`
	Workspace string `json:"workspace"`
	Profile   string `json:"profile"`
	Status    string `json:"status"`
	Reused    bool   `json:"reused"`
}

type JobGetInput struct {
	Workspace    string `json:"workspace" jsonschema:"Target workspace name"`
	JobID        string `json:"job_id" jsonschema:"Job identifier returned by run_command"`
	WaitSeconds  int    `json:"wait_seconds,omitempty" jsonschema:"Bounded long-poll wait in seconds (0..20)"`
	StdoutOffset int64  `json:"stdout_offset,omitempty" jsonschema:"Byte offset into stdout log (default 0)"`
	StderrOffset int64  `json:"stderr_offset,omitempty" jsonschema:"Byte offset into stderr log (default 0)"`
	MaxBytes     int64  `json:"max_bytes,omitempty" jsonschema:"Maximum bytes per stream returned in this call"`
}

type JobCancelInput struct {
	Workspace string `json:"workspace" jsonschema:"Target workspace name"`
	JobID     string `json:"job_id" jsonschema:"Job identifier to cancel"`
}

type JobCancelOutput struct {
	JobID      string `json:"job_id"`
	Workspace  string `json:"workspace"`
	Status     string `json:"status"`
	FinishedAt string `json:"finished_at,omitempty"`
}

type JobListInput struct {
	Workspace string `json:"workspace" jsonschema:"Target workspace name"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Maximum jobs to return (default 50, max 200)"`
}

type JobListOutput struct {
	Workspace string            `json:"workspace"`
	Jobs      []jobs.JobSummary `json:"jobs"`
}

type LSPDiagnosticsInput struct {
	Workspace   string `json:"workspace" jsonschema:"Target workspace name"`
	Path        string `json:"path" jsonschema:"Relative file path inside workspace"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"Optional bounded wait in seconds for publishDiagnostics after file sync (default 3, capped by server config)"`
}

type LSPPositionInput struct {
	Workspace string `json:"workspace" jsonschema:"Target workspace name"`
	Path      string `json:"path" jsonschema:"Relative file path inside workspace"`
	Line      int    `json:"line" jsonschema:"1-based line number"`
	Character int    `json:"character" jsonschema:"1-based character offset on the line"`
}

type LSPSymbolsInput struct {
	Workspace string `json:"workspace" jsonschema:"Target workspace name"`
	Path      string `json:"path,omitempty" jsonschema:"Relative file path for document symbols (or language hint when query is provided)"`
	Query     string `json:"query,omitempty" jsonschema:"Workspace symbol search query (when provided, queries workspace/symbol instead of documentSymbol)"`
}

func (s *Server) registerTools() {
	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "workspace_create",
		Description: "Create an isolated workspace using an admin-configured execution profile.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in WorkspaceCreateInput) (*mcp.CallToolResult, WorkspaceCreateOutput, error) {
		meta, err := s.wsMgr.Create(in.Name, in.Profile)
		if err != nil {
			s.auditErr("workspace_create", in.Name, "", err)
			return nil, WorkspaceCreateOutput{}, err
		}
		s.auditOK("workspace_create", meta.Name, "", map[string]any{"profile": meta.Profile})
		return nil, WorkspaceCreateOutput{Workspace: s.wsMgr.SummaryOf(meta)}, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "workspace_list",
		Description: "List existing workspaces and available admin-configured profiles.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ WorkspaceListInput) (*mcp.CallToolResult, WorkspaceListOutput, error) {
		list, err := s.wsMgr.List()
		if err != nil {
			s.auditErr("workspace_list", "", "", err)
			return nil, WorkspaceListOutput{}, err
		}
		if list == nil {
			list = []workspace.Summary{}
		}
		profiles := make([]ProfileSummary, 0, len(s.cfg.Profiles))
		for name, prof := range s.cfg.Profiles {
			profiles = append(profiles, ProfileSummary{
				Name:        name,
				Runtime:     prof.Runtime,
				Description: prof.Description,
			})
		}
		sort.Slice(profiles, func(i, j int) bool { return profiles[i].Name < profiles[j].Name })
		s.auditOK("workspace_list", "", "", map[string]any{"count": len(list)})
		return nil, WorkspaceListOutput{
			Workspaces:     list,
			Profiles:       profiles,
			DefaultProfile: s.cfg.DefaultProfile,
		}, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "read_file",
		Description: "Read a bounded byte slice from a relative file path inside a workspace.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in ReadFileInput) (*mcp.CallToolResult, *workspace.ReadResult, error) {
		res, err := s.wsMgr.ReadFile(in.Workspace, in.Path, in.Offset, in.Limit)
		if err != nil {
			s.auditErr("read_file", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("read_file", in.Workspace, "", map[string]any{"path": res.Path, "bytes": res.BytesRead})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "write_file",
		Description: "Write a file to a relative path inside a workspace (rejects path traversal and symlinks).",
		InputSchema: writeFileInputSchema(),
	}, func(_ context.Context, _ *mcp.CallToolRequest, in WriteFileInput) (*mcp.CallToolResult, *workspace.WriteResult, error) {
		createDirs := true
		if in.CreateDirs != nil {
			createDirs = *in.CreateDirs
		}
		res, err := s.wsMgr.WriteFile(in.Workspace, in.Path, in.Content, createDirs)
		if err != nil {
			s.auditErr("write_file", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("write_file", in.Workspace, "", map[string]any{"path": res.Path, "bytes": res.BytesWritten})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "apply_patch",
		Description: "Apply targeted text edits or a unified diff to a workspace file.",
		InputSchema: applyPatchInputSchema(),
	}, func(_ context.Context, _ *mcp.CallToolRequest, in ApplyPatchInput) (*mcp.CallToolResult, *workspace.PatchResult, error) {
		res, err := s.wsMgr.ApplyPatch(in.Workspace, in.Path, in.Edits, in.UnifiedDiff)
		if err != nil {
			s.auditErr("apply_patch", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("apply_patch", in.Workspace, "", map[string]any{"path": res.Path, "edits": res.EditsApplied})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "search_files",
		Description: "Search text or regex matches across files inside a workspace.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in SearchFilesInput) (*mcp.CallToolResult, *workspace.SearchResult, error) {
		res, err := s.wsMgr.SearchFiles(in.Workspace, in.Query, in.Path, in.Glob, in.IsRegex, in.CaseSensitive, in.MaxMatches)
		if err != nil {
			s.auditErr("search_files", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("search_files", in.Workspace, "", map[string]any{"matches": len(res.Matches), "files_scanned": res.FilesScanned})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "run_command",
		Description: "Start a detached, sandboxed async command job in a workspace. Poll status/output with job_get.",
		InputSchema: runCommandInputSchema(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RunCommandInput) (*mcp.CallToolResult, RunCommandOutput, error) {
		envMap := make(map[string]string, len(in.Env))
		for _, kv := range in.Env {
			envMap[kv.Name] = kv.Value
		}
		meta, reused, err := s.jobMgr.StartJobContext(ctx, jobs.StartRequest{
			Workspace:      in.Workspace,
			Command:        in.Command,
			Argv:           in.Argv,
			Workdir:        in.Workdir,
			Env:            envMap,
			TimeoutSeconds: in.TimeoutSeconds,
			IdempotencyKey: in.IdempotencyKey,
		})
		if err != nil {
			s.auditErr("run_command", in.Workspace, "", err)
			return nil, RunCommandOutput{}, err
		}
		s.auditOK("run_command", meta.Workspace, meta.JobID, map[string]any{"reused": reused, "profile": meta.Profile})
		return nil, RunCommandOutput{
			JobID:     meta.JobID,
			Workspace: meta.Workspace,
			Profile:   meta.Profile,
			Status:    meta.Status,
			Reused:    reused,
		}, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "job_get",
		Description: "Get job status and incremental stdout/stderr slices, with optional bounded wait <= 20s.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in JobGetInput) (*mcp.CallToolResult, *jobs.JobView, error) {
		view, err := s.jobMgr.GetJob(ctx, jobs.GetRequest{
			Workspace:    in.Workspace,
			JobID:        in.JobID,
			WaitSeconds:  in.WaitSeconds,
			StdoutOffset: in.StdoutOffset,
			StderrOffset: in.StderrOffset,
			MaxBytes:     in.MaxBytes,
		})
		if err != nil {
			s.auditErr("job_get", in.Workspace, in.JobID, err)
			return nil, nil, err
		}
		s.auditOK("job_get", in.Workspace, in.JobID, map[string]any{"status": view.Status})
		return nil, view, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "job_cancel",
		Description: "Cancel a running sandbox job in a workspace.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in JobCancelInput) (*mcp.CallToolResult, JobCancelOutput, error) {
		meta, err := s.jobMgr.CancelJob(in.Workspace, in.JobID)
		if err != nil {
			s.auditErr("job_cancel", in.Workspace, in.JobID, err)
			return nil, JobCancelOutput{}, err
		}
		s.auditOK("job_cancel", meta.Workspace, meta.JobID, map[string]any{"status": meta.Status})
		return nil, JobCancelOutput{
			JobID:      meta.JobID,
			Workspace:  meta.Workspace,
			Status:     meta.Status,
			FinishedAt: meta.FinishedAt,
		}, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "job_list",
		Description: "List recent sandbox jobs for a workspace.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in JobListInput) (*mcp.CallToolResult, JobListOutput, error) {
		list, err := s.jobMgr.ListJobs(in.Workspace, in.Limit)
		if err != nil {
			s.auditErr("job_list", in.Workspace, "", err)
			return nil, JobListOutput{}, err
		}
		if list == nil {
			list = []jobs.JobSummary{}
		}
		s.auditOK("job_list", in.Workspace, "", map[string]any{"count": len(list)})
		return nil, JobListOutput{
			Workspace: in.Workspace,
			Jobs:      list,
		}, nil
	})
}

func (s *Server) registerLSPTools() {
	falseVal := false
	readOnly := &mcp.ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: &falseVal,
		IdempotentHint:  true,
		OpenWorldHint:   &falseVal,
	}

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "lsp_diagnostics",
		Description: "Sync a workspace file from disk with its language server and return bounded diagnostics (1-based line/character) plus settled/pending status.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in LSPDiagnosticsInput) (*mcp.CallToolResult, *lsp.DiagnosticsResult, error) {
		res, err := s.lspMgr.Diagnostics(ctx, in.Workspace, in.Path, in.WaitSeconds)
		if err != nil {
			s.auditErr("lsp_diagnostics", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("lsp_diagnostics", in.Workspace, "", map[string]any{
			"path":     res.Path,
			"language": res.Language,
			"status":   res.Status,
			"count":    len(res.Diagnostics),
		})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "lsp_hover",
		Description: "Return markdown or plain-text hover documentation at a 1-based line and character position in a workspace file.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in LSPPositionInput) (*mcp.CallToolResult, *lsp.HoverResult, error) {
		res, err := s.lspMgr.Hover(ctx, in.Workspace, in.Path, in.Line, in.Character)
		if err != nil {
			s.auditErr("lsp_hover", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("lsp_hover", in.Workspace, "", map[string]any{
			"path":     res.Path,
			"language": res.Language,
			"found":    res.Found,
		})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "lsp_definition",
		Description: "Resolve go-to-definition locations (workspace-relative path and 1-based line/character) for a symbol in a workspace file.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in LSPPositionInput) (*mcp.CallToolResult, *lsp.LocationsResult, error) {
		res, err := s.lspMgr.Definition(ctx, in.Workspace, in.Path, in.Line, in.Character)
		if err != nil {
			s.auditErr("lsp_definition", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("lsp_definition", in.Workspace, "", map[string]any{
			"path":     res.Path,
			"language": res.Language,
			"count":    len(res.Locations),
		})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "lsp_references",
		Description: "Find workspace-relative reference locations (1-based line/character) for a symbol in a workspace file.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in LSPPositionInput) (*mcp.CallToolResult, *lsp.LocationsResult, error) {
		res, err := s.lspMgr.References(ctx, in.Workspace, in.Path, in.Line, in.Character)
		if err != nil {
			s.auditErr("lsp_references", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("lsp_references", in.Workspace, "", map[string]any{
			"path":     res.Path,
			"language": res.Language,
			"count":    len(res.Locations),
		})
		return nil, res, nil
	})

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "lsp_symbols",
		Description: "List bounded document symbols for a workspace file (when path is set) or search workspace symbols (when query is provided).",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in LSPSymbolsInput) (*mcp.CallToolResult, *lsp.SymbolsResult, error) {
		res, err := s.lspMgr.Symbols(ctx, in.Workspace, in.Path, in.Query)
		if err != nil {
			s.auditErr("lsp_symbols", in.Workspace, "", err)
			return nil, nil, err
		}
		s.auditOK("lsp_symbols", in.Workspace, "", map[string]any{
			"path":      res.Path,
			"has_query": res.Query != "",
			"count":     len(res.Symbols),
		})
		return nil, res, nil
	})
}

func (s *Server) auditOK(action, ws, jobID string, details map[string]any) {
	s.auditor.Log(audit.Event{
		Action:    action,
		Workspace: ws,
		JobID:     jobID,
		Outcome:   "ok",
		Details:   details,
	})
}

func (s *Server) auditErr(action, ws, jobID string, err error) {
	s.auditor.Log(audit.Event{
		Action:    action,
		Workspace: ws,
		JobID:     jobID,
		Outcome:   "error",
		Error:     err.Error(),
	})
}
