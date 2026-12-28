package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/sandbox"
	"github.com/braccae/code-sandbox/internal/workspace"
)

const (
	MaxDiagnosticsReturned = 100
	MaxDiagnosticMsgBytes  = 2000
	MaxHoverBytes          = 32 * 1024
	MaxDefinitionLocations = 50
	MaxReferenceLocations  = 100
	MaxSymbolsReturned     = 100
	MaxDocumentBytes       = 2 * 1024 * 1024
	MaxDetectScanFiles     = 500
)

// --- Public MCP Result Types (1-based line/character) ---

type RangeView struct {
	StartLine      int `json:"start_line"`
	StartCharacter int `json:"start_character"`
	EndLine        int `json:"end_line"`
	EndCharacter   int `json:"end_character"`
}

type DiagnosticItem struct {
	Severity     string `json:"severity"`
	Message      string `json:"message"`
	Source       string `json:"source,omitempty"`
	Code         string `json:"code,omitempty"`
	Line         int    `json:"line"`
	Character    int    `json:"character"`
	EndLine      int    `json:"end_line"`
	EndCharacter int    `json:"end_character"`
}

type DiagnosticsResult struct {
	Workspace   string           `json:"workspace"`
	Path        string           `json:"path"`
	Language    string           `json:"language"`
	Status      string           `json:"status"` // "settled" or "pending"
	Diagnostics []DiagnosticItem `json:"diagnostics"`
	Total       int              `json:"total"`
	Truncated   bool             `json:"truncated,omitempty"`
}

type HoverResult struct {
	Workspace string     `json:"workspace"`
	Path      string     `json:"path"`
	Language  string     `json:"language"`
	Found     bool       `json:"found"`
	Contents  string     `json:"contents,omitempty"`
	Range     *RangeView `json:"range,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
}

type LocationItem struct {
	Path         string `json:"path"`
	Line         int    `json:"line"`
	Character    int    `json:"character"`
	EndLine      int    `json:"end_line"`
	EndCharacter int    `json:"end_character"`
}

type LocationsResult struct {
	Workspace string         `json:"workspace"`
	Path      string         `json:"path"`
	Language  string         `json:"language"`
	Locations []LocationItem `json:"locations"`
	Truncated bool           `json:"truncated,omitempty"`
}

type SymbolItem struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Path          string `json:"path"`
	Line          int    `json:"line"`
	Character     int    `json:"character"`
	EndLine       int    `json:"end_line"`
	EndCharacter  int    `json:"end_character"`
	ContainerName string `json:"container_name,omitempty"`
	Detail        string `json:"detail,omitempty"`
}

type SymbolsResult struct {
	Workspace string       `json:"workspace"`
	Path      string       `json:"path,omitempty"`
	Query     string       `json:"query,omitempty"`
	Symbols   []SymbolItem `json:"symbols"`
	Truncated bool         `json:"truncated,omitempty"`
}

// Launcher builds the exec.Cmd for starting an LSP server for a workspace.
// Defaults to bwrap-isolated sandbox.BuildLSPCommand.
type Launcher func(cfg *config.Config, ws *workspace.Metadata, prof config.ProfileConfig, argv []string) (*exec.Cmd, error)

type sessionKey struct {
	workspace string
	language  string
}

type managedSession struct {
	key      sessionKey
	client   *Client
	lastUsed time.Time
	inFlight int
}

type startFlight struct {
	done chan struct{}
	sess *managedSession
	err  error
}

// Manager lazily manages persistent per-(workspace, language) LSP sessions.
type Manager struct {
	cfg      *config.Config
	wsMgr    *workspace.Manager
	registry *Registry
	logger   *slog.Logger
	launcher Launcher

	idleTimeout    time.Duration
	maxSessions    int
	requestTimeout time.Duration
	maxDocBytes    int64

	mu       sync.Mutex
	sessions map[sessionKey]*managedSession
	starting map[sessionKey]*startFlight
	closed   bool

	reapStop chan struct{}
	reapDone chan struct{}
}

// NewManager creates an LSP session manager for an enabled LSP config.
func NewManager(cfg *config.Config, wsMgr *workspace.Manager, logger *slog.Logger) (*Manager, error) {
	if cfg == nil || cfg.LSP == nil || !cfg.LSP.Enabled {
		return nil, errors.New("LSP is not enabled in config")
	}
	idleSec := cfg.LSP.IdleTimeoutSeconds
	if idleSec <= 0 {
		idleSec = config.DefaultLSPIdleTimeoutSec
	}
	maxSess := cfg.LSP.MaxSessions
	if maxSess <= 0 {
		maxSess = config.DefaultLSPMaxSessions
	}
	reqSec := cfg.LSP.RequestTimeoutSeconds
	if reqSec <= 0 {
		reqSec = config.DefaultLSPRequestTimeoutSec
	}
	maxDoc := int64(MaxDocumentBytes)
	if cfg.MaxWriteBytes > maxDoc {
		maxDoc = cfg.MaxWriteBytes
	}

	m := &Manager{
		cfg:            cfg,
		wsMgr:          wsMgr,
		registry:       NewRegistry(cfg.LSP),
		logger:         logger,
		launcher:       defaultBwrapLauncher,
		idleTimeout:    time.Duration(idleSec) * time.Second,
		maxSessions:    maxSess,
		requestTimeout: time.Duration(reqSec) * time.Second,
		maxDocBytes:    maxDoc,
		sessions:       make(map[sessionKey]*managedSession),
		starting:       make(map[sessionKey]*startFlight),
		reapStop:       make(chan struct{}),
		reapDone:       make(chan struct{}),
	}

	go m.reapLoop()
	return m, nil
}

// SetLauncher overrides the command launcher (intended for tests with a fake LSP binary).
func (m *Manager) SetLauncher(l Launcher) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l != nil {
		m.launcher = l
	}
}

// Close stops the idle reaper and gracefully shuts down all active LSP sessions.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	toClose := make([]*Client, 0, len(m.sessions))
	for k, s := range m.sessions {
		toClose = append(toClose, s.client)
		delete(m.sessions, k)
	}
	close(m.reapStop)
	m.mu.Unlock()

	<-m.reapDone

	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, c := range toClose {
		wg.Add(1)
		go func(cl *Client) {
			defer wg.Done()
			cl.Close(shutCtx)
		}(c)
	}
	wg.Wait()
}

func defaultBwrapLauncher(cfg *config.Config, ws *workspace.Metadata, prof config.ProfileConfig, argv []string) (*exec.Cmd, error) {
	spec, err := sandbox.BuildLSPCommand(cfg, ws, prof, argv)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Env = spec.Env
	return cmd, nil
}

// Diagnostics syncs the file and returns diagnostics, waiting up to waitSeconds (bounded)
// for a publishDiagnostics notification if the document changed or has not published yet.
func (m *Manager) Diagnostics(ctx context.Context, wsName, relPath string, waitSeconds int) (*DiagnosticsResult, error) {
	ws, prof, cleanPath, spec, langID, err := m.resolveTarget(wsName, relPath)
	if err != nil {
		return nil, err
	}

	maxWait := config.MaxLSPDiagWaitSec
	if reqSec := int(m.requestTimeout / time.Second); reqSec > 0 && reqSec < maxWait {
		maxWait = reqSec
	}
	if waitSeconds < 0 {
		return nil, errors.New("wait_seconds must be >= 0")
	}
	if waitSeconds == 0 {
		waitSeconds = config.DefaultLSPDiagWaitSec
		if waitSeconds > maxWait {
			waitSeconds = maxWait
		}
	} else if waitSeconds > maxWait {
		waitSeconds = maxWait
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout+time.Duration(waitSeconds)*time.Second)
	defer cancel()

	sess, err := m.acquireSession(reqCtx, ws, prof, spec)
	if err != nil {
		return nil, err
	}
	defer m.releaseSession(sess)

	uri, changed, diagGenBefore, err := sess.client.SyncDocument(ws.WorkDir, cleanPath, langID, m.maxDocBytes)
	if err != nil {
		m.evictIfDead(sess)
		return nil, err
	}

	var diags []Diagnostic
	var settled bool
	if changed || diagGenBefore == 0 {
		diags, settled, err = sess.client.WaitDiagnostics(reqCtx, uri, diagGenBefore, time.Duration(waitSeconds)*time.Second)
		if err != nil {
			m.evictIfDead(sess)
			return nil, err
		}
	} else {
		diags, _, err = sess.client.WaitDiagnostics(reqCtx, uri, 0, 0)
		if err != nil {
			m.evictIfDead(sess)
			return nil, err
		}
		settled = true
	}

	status := "pending"
	if settled {
		status = "settled"
	}

	total := len(diags)
	truncated := false
	if len(diags) > MaxDiagnosticsReturned {
		diags = diags[:MaxDiagnosticsReturned]
		truncated = true
	}

	items := make([]DiagnosticItem, 0, len(diags))
	for _, d := range diags {
		msg := d.Message
		if len(msg) > MaxDiagnosticMsgBytes {
			msg = msg[:MaxDiagnosticMsgBytes] + "..."
		}
		items = append(items, DiagnosticItem{
			Severity:     diagnosticSeverityName(d.Severity),
			Message:      msg,
			Source:       d.Source,
			Code:         diagnosticCodeString(d.Code),
			Line:         d.Range.Start.Line + 1,
			Character:    d.Range.Start.Character + 1,
			EndLine:      d.Range.End.Line + 1,
			EndCharacter: d.Range.End.Character + 1,
		})
	}

	return &DiagnosticsResult{
		Workspace:   ws.Name,
		Path:        cleanPath,
		Language:    spec.Language,
		Status:      status,
		Diagnostics: items,
		Total:       total,
		Truncated:   truncated,
	}, nil
}

// Hover returns markdown/plain hover text at a 1-based (line, character) position.
func (m *Manager) Hover(ctx context.Context, wsName, relPath string, line, character int) (*HoverResult, error) {
	if line < 1 || character < 1 {
		return nil, errors.New("line and character must be >= 1 (1-based)")
	}
	ws, prof, cleanPath, spec, langID, err := m.resolveTarget(wsName, relPath)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout)
	defer cancel()

	sess, err := m.acquireSession(reqCtx, ws, prof, spec)
	if err != nil {
		return nil, err
	}
	defer m.releaseSession(sess)

	uri, _, _, err := sess.client.SyncDocument(ws.WorkDir, cleanPath, langID, m.maxDocBytes)
	if err != nil {
		m.evictIfDead(sess)
		return nil, err
	}

	var raw json.RawMessage
	err = sess.client.Call(reqCtx, "textDocument/hover", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     Position{Line: line - 1, Character: character - 1},
	}, &raw)
	if err != nil {
		m.evictIfDead(sess)
		return nil, err
	}

	res := &HoverResult{
		Workspace: ws.Name,
		Path:      cleanPath,
		Language:  spec.Language,
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return res, nil
	}

	var h Hover
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, fmt.Errorf("decode hover result: %w", err)
	}
	text := formatHoverContents(h.Contents)
	if text == "" {
		return res, nil
	}
	if len(text) > MaxHoverBytes {
		text = text[:MaxHoverBytes] + "\n...[truncated]"
		res.Truncated = true
	}
	res.Found = true
	res.Contents = text
	if h.Range != nil {
		res.Range = &RangeView{
			StartLine:      h.Range.Start.Line + 1,
			StartCharacter: h.Range.Start.Character + 1,
			EndLine:        h.Range.End.Line + 1,
			EndCharacter:   h.Range.End.Character + 1,
		}
	}
	return res, nil
}

// Definition returns workspace-relative locations for textDocument/definition at 1-based (line, character).
func (m *Manager) Definition(ctx context.Context, wsName, relPath string, line, character int) (*LocationsResult, error) {
	return m.queryLocations(ctx, wsName, relPath, line, character, "textDocument/definition", MaxDefinitionLocations)
}

// References returns workspace-relative locations for textDocument/references at 1-based (line, character).
func (m *Manager) References(ctx context.Context, wsName, relPath string, line, character int) (*LocationsResult, error) {
	return m.queryLocations(ctx, wsName, relPath, line, character, "textDocument/references", MaxReferenceLocations)
}

func (m *Manager) queryLocations(ctx context.Context, wsName, relPath string, line, character int, method string, maxLocs int) (*LocationsResult, error) {
	if line < 1 || character < 1 {
		return nil, errors.New("line and character must be >= 1 (1-based)")
	}
	ws, prof, cleanPath, spec, langID, err := m.resolveTarget(wsName, relPath)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout)
	defer cancel()

	sess, err := m.acquireSession(reqCtx, ws, prof, spec)
	if err != nil {
		return nil, err
	}
	defer m.releaseSession(sess)

	uri, _, _, err := sess.client.SyncDocument(ws.WorkDir, cleanPath, langID, m.maxDocBytes)
	if err != nil {
		m.evictIfDead(sess)
		return nil, err
	}

	var params any
	if method == "textDocument/references" {
		params = ReferenceParams{
			TextDocument: TextDocumentIdentifier{URI: uri},
			Position:     Position{Line: line - 1, Character: character - 1},
			Context:      ReferenceContext{IncludeDeclaration: true},
		}
	} else {
		params = TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: uri},
			Position:     Position{Line: line - 1, Character: character - 1},
		}
	}

	var raw json.RawMessage
	if err := sess.client.Call(reqCtx, method, params, &raw); err != nil {
		m.evictIfDead(sess)
		return nil, err
	}

	locs := parseLocations(raw)
	items := make([]LocationItem, 0, len(locs))
	seen := make(map[LocationItem]bool, len(locs))
	truncated := false
	for _, loc := range locs {
		// Reject any URI outside /workspace.
		p, err := URIToRelPath(loc.URI)
		if err != nil {
			continue
		}
		item := LocationItem{
			Path:         p,
			Line:         loc.Range.Start.Line + 1,
			Character:    loc.Range.Start.Character + 1,
			EndLine:      loc.Range.End.Line + 1,
			EndCharacter: loc.Range.End.Character + 1,
		}
		if seen[item] {
			continue
		}
		seen[item] = true
		if len(items) >= maxLocs {
			truncated = true
			break
		}
		items = append(items, item)
	}

	return &LocationsResult{
		Workspace: ws.Name,
		Path:      cleanPath,
		Language:  spec.Language,
		Locations: items,
		Truncated: truncated,
	}, nil
}

// Symbols returns document symbols when path is provided (and query is empty),
// or workspace/symbol matches when query is provided.
func (m *Manager) Symbols(ctx context.Context, wsName, relPath, query string) (*SymbolsResult, error) {
	relPath = strings.TrimSpace(relPath)
	query = strings.TrimSpace(query)
	if relPath == "" && query == "" {
		return nil, errors.New("provide path for document symbols or query for workspace symbols")
	}

	// Document symbols mode (path set, query empty).
	if query == "" {
		ws, prof, cleanPath, spec, langID, err := m.resolveTarget(wsName, relPath)
		if err != nil {
			return nil, err
		}
		reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout)
		defer cancel()

		sess, err := m.acquireSession(reqCtx, ws, prof, spec)
		if err != nil {
			return nil, err
		}
		defer m.releaseSession(sess)

		uri, _, _, err := sess.client.SyncDocument(ws.WorkDir, cleanPath, langID, m.maxDocBytes)
		if err != nil {
			m.evictIfDead(sess)
			return nil, err
		}

		var raw json.RawMessage
		if err := sess.client.Call(reqCtx, "textDocument/documentSymbol", DocumentSymbolParams{
			TextDocument: TextDocumentIdentifier{URI: uri},
		}, &raw); err != nil {
			m.evictIfDead(sess)
			return nil, err
		}

		syms, truncated := parseDocumentSymbols(raw, cleanPath, MaxSymbolsReturned)
		return &SymbolsResult{
			Workspace: ws.Name,
			Path:      cleanPath,
			Symbols:   syms,
			Truncated: truncated,
		}, nil
	}

	// Workspace symbols mode (query provided).
	ws, prof, err := m.wsMgr.Get(wsName)
	if err != nil {
		return nil, err
	}
	if prof.Runtime != "" && prof.Runtime != config.RuntimeHost {
		return nil, fmt.Errorf("LSP is only supported for host-runtime workspaces (workspace %q uses runtime %q)", ws.Name, prof.Runtime)
	}

	var specs []ServerSpec
	cleanPath := ""
	if relPath != "" {
		cp, err := workspace.CleanRelPath(relPath, false)
		if err != nil {
			return nil, err
		}
		spec, _, ok := m.registry.ResolveFile(cp)
		if !ok {
			return nil, fmt.Errorf("no LSP server configured for file %q", cp)
		}
		cleanPath = cp
		specs = []ServerSpec{spec}
	} else {
		specs = m.resolveWorkspaceLanguages(ws)
		if len(specs) == 0 {
			return &SymbolsResult{
				Workspace: ws.Name,
				Query:     query,
				Symbols:   []SymbolItem{},
			}, nil
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, m.requestTimeout)
	defer cancel()

	all := make([]SymbolItem, 0)
	truncated := false
	var firstErr error
	queried := 0

	for _, spec := range specs {
		if len(all) >= MaxSymbolsReturned {
			truncated = true
			break
		}
		sess, err := m.acquireSession(reqCtx, ws, prof, spec)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var raw json.RawMessage
		callErr := sess.client.Call(reqCtx, "workspace/symbol", WorkspaceSymbolParams{Query: query}, &raw)
		if callErr != nil {
			m.evictIfDead(sess)
			if firstErr == nil {
				firstErr = callErr
			}
		} else {
			queried++
			remaining := MaxSymbolsReturned - len(all)
			parsed, wasTrunc := parseWorkspaceSymbols(raw, remaining)
			all = append(all, parsed...)
			if wasTrunc {
				truncated = true
			}
		}
		m.releaseSession(sess)
	}

	if queried == 0 && firstErr != nil {
		return nil, firstErr
	}

	return &SymbolsResult{
		Workspace: ws.Name,
		Path:      cleanPath,
		Query:     query,
		Symbols:   all,
		Truncated: truncated,
	}, nil
}

func (m *Manager) resolveTarget(wsName, relPath string) (*workspace.Metadata, config.ProfileConfig, string, ServerSpec, string, error) {
	ws, prof, err := m.wsMgr.Get(wsName)
	if err != nil {
		return nil, config.ProfileConfig{}, "", ServerSpec{}, "", err
	}
	if prof.Runtime != "" && prof.Runtime != config.RuntimeHost {
		return nil, config.ProfileConfig{}, "", ServerSpec{}, "", fmt.Errorf("LSP is only supported for host-runtime workspaces (workspace %q uses runtime %q)", ws.Name, prof.Runtime)
	}
	cleanPath, err := workspace.CleanRelPath(relPath, false)
	if err != nil {
		return nil, config.ProfileConfig{}, "", ServerSpec{}, "", err
	}
	spec, langID, ok := m.registry.ResolveFile(cleanPath)
	if !ok {
		return nil, config.ProfileConfig{}, "", ServerSpec{}, "", fmt.Errorf("no LSP server configured for file %q", cleanPath)
	}
	return ws, prof, cleanPath, spec, langID, nil
}

func (m *Manager) resolveWorkspaceLanguages(ws *workspace.Metadata) []ServerSpec {
	// Prefer already-active sessions for this workspace.
	m.mu.Lock()
	activeLangs := make(map[string]bool)
	for k, s := range m.sessions {
		if k.workspace == ws.Name && s.client.Alive() {
			activeLangs[k.language] = true
		}
	}
	m.mu.Unlock()

	if len(activeLangs) > 0 {
		langs := make([]string, 0, len(activeLangs))
		for l := range activeLangs {
			langs = append(langs, l)
		}
		sort.Strings(langs)
		out := make([]ServerSpec, 0, len(langs))
		for _, l := range langs {
			if spec, ok := m.registry.Get(l); ok {
				out = append(out, spec)
			}
		}
		return out
	}

	// Otherwise perform a fast bounded scan of workspace files via os.Root.
	root, err := os.OpenRoot(ws.WorkDir)
	if err != nil {
		return nil
	}
	defer root.Close()

	found := make(map[string]ServerSpec)
	scanned := 0
	errStop := errors.New("scan limit")
	_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == "." {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == ".venv" || d.Name() == "venv" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		scanned++
		if spec, _, ok := m.registry.ResolveFile(p); ok {
			found[spec.Language] = spec
		}
		if scanned >= MaxDetectScanFiles {
			return errStop
		}
		return nil
	})

	langs := make([]string, 0, len(found))
	for l := range found {
		langs = append(langs, l)
	}
	sort.Strings(langs)
	out := make([]ServerSpec, 0, len(langs))
	for _, l := range langs {
		out = append(out, found[l])
		if len(out) >= m.maxSessions {
			break
		}
	}
	return out
}

func (m *Manager) acquireSession(ctx context.Context, ws *workspace.Metadata, prof config.ProfileConfig, spec ServerSpec) (*managedSession, error) {
	key := sessionKey{workspace: ws.Name, language: spec.Language}

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errors.New("LSP manager is closed")
		}
		if s, ok := m.sessions[key]; ok {
			if s.client.Alive() {
				s.inFlight++
				s.lastUsed = time.Now()
				m.mu.Unlock()
				return s, nil
			}
			// Dead session; clean it up and fall through to restart.
			delete(m.sessions, key)
			go s.client.Close(context.Background())
		}

		// If another goroutine is already starting this (workspace, language), wait for it.
		if flight, ok := m.starting[key]; ok {
			m.mu.Unlock()
			select {
			case <-flight.done:
				if flight.err != nil {
					return nil, flight.err
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// Enforce max_sessions by evicting the LRU idle session if needed.
		var evicted *Client
		if len(m.sessions)+len(m.starting) >= m.maxSessions {
			var victimKey sessionKey
			var victim *managedSession
			for k, s := range m.sessions {
				if s.inFlight > 0 {
					continue
				}
				if victim == nil || s.lastUsed.Before(victim.lastUsed) {
					victimKey = k
					victim = s
				}
			}
			if victim == nil {
				m.mu.Unlock()
				return nil, fmt.Errorf("LSP session limit (%d) reached; all sessions busy", m.maxSessions)
			}
			delete(m.sessions, victimKey)
			evicted = victim.client
		}

		flight := &startFlight{done: make(chan struct{})}
		m.starting[key] = flight
		launcher := m.launcher
		m.mu.Unlock()

		if evicted != nil {
			go evicted.Close(context.Background())
		}

		// Start and initialize the new LSP server outside m.mu.
		sess, err := m.startNewSession(ctx, launcher, ws, prof, spec, key)

		m.mu.Lock()
		delete(m.starting, key)
		if err == nil && m.closed {
			err = errors.New("LSP manager closed during startup")
			go sess.client.Close(context.Background())
			sess = nil
		}
		if err == nil {
			sess.inFlight = 1
			sess.lastUsed = time.Now()
			m.sessions[key] = sess
		}
		flight.sess = sess
		flight.err = err
		close(flight.done)
		m.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return sess, nil
	}
}

func (m *Manager) startNewSession(ctx context.Context, launcher Launcher, ws *workspace.Metadata, prof config.ProfileConfig, spec ServerSpec, key sessionKey) (*managedSession, error) {
	cmd, err := launcher(m.cfg, ws, prof, spec.Command)
	if err != nil {
		return nil, err
	}
	client, err := Start(cmd, m.logger)
	if err != nil {
		return nil, err
	}
	if err := client.Initialize(ctx); err != nil {
		stderrTail := client.StderrTail()
		client.Close(context.Background())
		if stderrTail != "" {
			return nil, fmt.Errorf("%w (stderr: %s)", err, stderrTail)
		}
		return nil, err
	}
	return &managedSession{
		key:      key,
		client:   client,
		lastUsed: time.Now(),
	}, nil
}

func (m *Manager) releaseSession(s *managedSession) {
	m.mu.Lock()
	if s.inFlight > 0 {
		s.inFlight--
	}
	s.lastUsed = time.Now()
	m.mu.Unlock()
}

func (m *Manager) evictIfDead(s *managedSession) {
	if s.client.Alive() {
		return
	}
	m.mu.Lock()
	if cur, ok := m.sessions[s.key]; ok && cur == s {
		delete(m.sessions, s.key)
	}
	m.mu.Unlock()
	go s.client.Close(context.Background())
}

func (m *Manager) reapLoop() {
	defer close(m.reapDone)
	interval := m.idleTimeout / 4
	if interval < 100*time.Millisecond {
		interval = 100 * time.Millisecond
	}
	if interval > 30*time.Second {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.reapStop:
			return
		case now := <-ticker.C:
			var expired []*Client
			m.mu.Lock()
			for k, s := range m.sessions {
				if !s.client.Alive() || (s.inFlight == 0 && now.Sub(s.lastUsed) >= m.idleTimeout) {
					expired = append(expired, s.client)
					delete(m.sessions, k)
				}
			}
			m.mu.Unlock()
			for _, cl := range expired {
				go cl.Close(context.Background())
			}
		}
	}
}

func parseDocumentSymbols(raw json.RawMessage, relPath string, maxItems int) ([]SymbolItem, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []SymbolItem{}, false
	}

	// Try hierarchical DocumentSymbol[] first (distinguished by presence of selectionRange or range without location).
	var docSyms []DocumentSymbol
	if err := json.Unmarshal(raw, &docSyms); err == nil && len(docSyms) > 0 && hasDocumentSymbolShape(raw) {
		out := make([]SymbolItem, 0, min(len(docSyms), maxItems))
		truncated := false
		var flatten func(list []DocumentSymbol, container string)
		flatten = func(list []DocumentSymbol, container string) {
			for _, ds := range list {
				if len(out) >= maxItems {
					truncated = true
					return
				}
				r := ds.SelectionRange
				if r.Start == (Position{}) && r.End == (Position{}) {
					r = ds.Range
				}
				out = append(out, SymbolItem{
					Name:          ds.Name,
					Kind:          symbolKindName(ds.Kind),
					Path:          relPath,
					Line:          r.Start.Line + 1,
					Character:     r.Start.Character + 1,
					EndLine:       r.End.Line + 1,
					EndCharacter:  r.End.Character + 1,
					ContainerName: container,
					Detail:        ds.Detail,
				})
				if len(ds.Children) > 0 {
					flatten(ds.Children, ds.Name)
				}
			}
		}
		flatten(docSyms, "")
		return out, truncated
	}

	// Fallback: flat SymbolInformation[].
	return parseWorkspaceSymbols(raw, maxItems)
}

func hasDocumentSymbolShape(raw json.RawMessage) bool {
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil || len(arr) == 0 {
		return false
	}
	_, hasLoc := arr[0]["location"]
	return !hasLoc
}

func parseWorkspaceSymbols(raw json.RawMessage, maxItems int) ([]SymbolItem, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []SymbolItem{}, false
	}
	var symInfos []SymbolInformation
	if err := json.Unmarshal(raw, &symInfos); err != nil {
		return []SymbolItem{}, false
	}
	out := make([]SymbolItem, 0, min(len(symInfos), maxItems))
	truncated := false
	for _, si := range symInfos {
		p, err := URIToRelPath(si.Location.URI)
		if err != nil {
			continue
		}
		if len(out) >= maxItems {
			truncated = true
			break
		}
		out = append(out, SymbolItem{
			Name:          si.Name,
			Kind:          symbolKindName(si.Kind),
			Path:          p,
			Line:          si.Location.Range.Start.Line + 1,
			Character:     si.Location.Range.Start.Character + 1,
			EndLine:       si.Location.Range.End.Line + 1,
			EndCharacter:  si.Location.Range.End.Character + 1,
			ContainerName: si.ContainerName,
		})
	}
	return out, truncated
}
