package lsp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/braccae/code-sandbox/internal/workspace"
)

const (
	maxStderrTailBytes = 8 * 1024
)

type rpcResult struct {
	result json.RawMessage
	err    error
}

type docState struct {
	version    int
	hash       [32]byte
	languageID string
}

type diagState struct {
	gen   uint64
	items []Diagnostic
}

// Client manages a single persistent LSP server process over JSON-RPC 2.0 stdio.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	logger *slog.Logger

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcResult
	closed    bool
	closeErr  error
	doneCh    chan struct{}
	doneOnce  sync.Once

	procDoneCh chan struct{}
	closeOnce  sync.Once

	docMu sync.Mutex
	docs  map[string]*docState

	diagMu      sync.Mutex
	diags       map[string]*diagState
	diagWaiters map[string]map[chan struct{}]struct{}

	stderrMu  sync.Mutex
	stderrBuf []byte
}

// Start launches the LSP server process and starts background I/O loops.
func Start(cmd *exec.Cmd, logger *slog.Logger) (*Client, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	} else {
		cmd.SysProcAttr.Setpgid = true
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("LSP stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("LSP stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("LSP stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start LSP server: %w", err)
	}

	c := &Client{
		cmd:         cmd,
		stdin:       stdin,
		logger:      logger,
		pending:     make(map[string]chan rpcResult),
		doneCh:      make(chan struct{}),
		procDoneCh:  make(chan struct{}),
		docs:        make(map[string]*docState),
		diags:       make(map[string]*diagState),
		diagWaiters: make(map[string]map[chan struct{}]struct{}),
	}

	go c.drainStderr(stderr)
	go c.readLoop(stdout)
	go c.waitProc()

	return c, nil
}

// Initialize performs the LSP initialize/initialized handshake with rootUri=file:///workspace.
func (c *Client) Initialize(ctx context.Context) error {
	initParams := map[string]any{
		"processId": nil,
		"clientInfo": map[string]any{
			"name":    "sandbox-mcp",
			"version": "0.1.0",
		},
		"rootUri": WorkspaceRootURI,
		"workspaceFolders": []map[string]any{
			{
				"uri":  WorkspaceRootURI,
				"name": "workspace",
			},
		},
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"synchronization": map[string]any{
					"dynamicRegistration": false,
					"willSave":            false,
					"didSave":             false,
				},
				"publishDiagnostics": map[string]any{
					"relatedInformation": false,
				},
				"hover": map[string]any{
					"contentFormat": []string{"markdown", "plaintext"},
				},
				"definition": map[string]any{
					"linkSupport": true,
				},
				"references": map[string]any{},
				"documentSymbol": map[string]any{
					"hierarchicalDocumentSymbolSupport": true,
				},
			},
			"workspace": map[string]any{
				"workspaceFolders": true,
				"symbol":           map[string]any{},
			},
		},
	}

	var initResult json.RawMessage
	if err := c.Call(ctx, "initialize", initParams, &initResult); err != nil {
		return fmt.Errorf("LSP initialize failed: %w", err)
	}
	if err := c.Notify("initialized", map[string]any{}); err != nil {
		return fmt.Errorf("LSP initialized notification failed: %w", err)
	}
	return nil
}

// Alive reports whether the LSP transport and process are still active.
func (c *Client) Alive() bool {
	select {
	case <-c.doneCh:
		return false
	case <-c.procDoneCh:
		return false
	default:
		return true
	}
}

// StderrTail returns the bounded tail of stderr output captured from the LSP server.
func (c *Client) StderrTail() string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	return strings.TrimSpace(string(c.stderrBuf))
}

// Call sends a JSON-RPC request and waits for the correlated response or context/process cancellation.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	idStr := strconv.FormatInt(id, 10)

	ch := make(chan rpcResult, 1)
	c.pendingMu.Lock()
	if c.closed {
		err := c.closeErr
		c.pendingMu.Unlock()
		if err == nil {
			err = errors.New("LSP client closed")
		}
		return err
	}
	c.pending[idStr] = ch
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, idStr)
		c.pendingMu.Unlock()
	}()

	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		reqObj["params"] = params
	}
	payload, err := json.Marshal(reqObj)
	if err != nil {
		return fmt.Errorf("marshal LSP request %s: %w", method, err)
	}

	if err := c.writePayload(payload); err != nil {
		return fmt.Errorf("send LSP request %s: %w", method, err)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 {
			if rawPtr, ok := out.(*json.RawMessage); ok {
				*rawPtr = append((*rawPtr)[:0], res.result...)
			} else if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("decode LSP response for %s: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("LSP request %s: %w", method, ctx.Err())
	case <-c.doneCh:
		c.pendingMu.Lock()
		err := c.closeErr
		c.pendingMu.Unlock()
		if err == nil {
			err = errors.New("LSP server exited unexpectedly")
		}
		return fmt.Errorf("LSP request %s: %w", method, err)
	}
}

// Notify sends a JSON-RPC notification without expecting a response.
func (c *Client) Notify(method string, params any) error {
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		reqObj["params"] = params
	}
	payload, err := json.Marshal(reqObj)
	if err != nil {
		return fmt.Errorf("marshal LSP notification %s: %w", method, err)
	}
	if err := c.writePayload(payload); err != nil {
		return fmt.Errorf("send LSP notification %s: %w", method, err)
	}
	return nil
}

// SyncDocument reads the current file from disk using os.Root (traversal/symlink-safe)
// and sends textDocument/didOpen or full-text textDocument/didChange when needed.
// It returns the canonical document URI, whether a change notification was sent,
// and the diagnostic generation counter observed immediately before sending the notification.
func (c *Client) SyncDocument(wsWorkDir, relPath, languageID string, maxDocBytes int64) (string, bool, uint64, error) {
	cleanPath, err := workspace.CleanRelPath(relPath, false)
	if err != nil {
		return "", false, 0, err
	}
	uri, err := RelPathToURI(cleanPath)
	if err != nil {
		return "", false, 0, err
	}

	data, err := readWorkspaceFileSafe(wsWorkDir, cleanPath, maxDocBytes)
	if err != nil {
		return "", false, 0, err
	}
	sum := sha256.Sum256(data)

	c.docMu.Lock()
	defer c.docMu.Unlock()

	diagGenBefore := c.diagGeneration(uri)
	st, opened := c.docs[uri]
	if !opened {
		err := c.Notify("textDocument/didOpen", map[string]any{
			"textDocument": TextDocumentItem{
				URI:        uri,
				LanguageID: languageID,
				Version:    1,
				Text:       string(data),
			},
		})
		if err != nil {
			return "", false, 0, err
		}
		c.docs[uri] = &docState{
			version:    1,
			hash:       sum,
			languageID: languageID,
		}
		return uri, true, diagGenBefore, nil
	}

	if st.hash != sum {
		nextVer := st.version + 1
		err := c.Notify("textDocument/didChange", map[string]any{
			"textDocument": VersionedTextDocumentIdentifier{
				URI:     uri,
				Version: nextVer,
			},
			"contentChanges": []map[string]string{
				{"text": string(data)},
			},
		})
		if err != nil {
			return "", false, 0, err
		}
		st.version = nextVer
		st.hash = sum
		return uri, true, diagGenBefore, nil
	}

	return uri, false, diagGenBefore, nil
}

// WaitDiagnostics waits for a publishDiagnostics notification for uri with generation > afterGen
// up to waitTimeout. If no new publish arrives in time, settled is false and any cached diagnostics
// are returned.
func (c *Client) WaitDiagnostics(ctx context.Context, uri string, afterGen uint64, waitTimeout time.Duration) ([]Diagnostic, bool, error) {
	c.diagMu.Lock()
	if st, ok := c.diags[uri]; ok && st.gen > afterGen {
		cp := append([]Diagnostic(nil), st.items...)
		c.diagMu.Unlock()
		return cp, true, nil
	}
	if waitTimeout <= 0 {
		var cp []Diagnostic
		if st, ok := c.diags[uri]; ok {
			cp = append([]Diagnostic(nil), st.items...)
		}
		c.diagMu.Unlock()
		return cp, false, nil
	}

	ch := make(chan struct{})
	if c.diagWaiters[uri] == nil {
		c.diagWaiters[uri] = make(map[chan struct{}]struct{})
	}
	c.diagWaiters[uri][ch] = struct{}{}
	c.diagMu.Unlock()

	defer func() {
		c.diagMu.Lock()
		if set := c.diagWaiters[uri]; set != nil {
			delete(set, ch)
			if len(set) == 0 {
				delete(c.diagWaiters, uri)
			}
		}
		c.diagMu.Unlock()
	}()

	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case <-ch:
		c.diagMu.Lock()
		var cp []Diagnostic
		settled := false
		if st, ok := c.diags[uri]; ok {
			cp = append([]Diagnostic(nil), st.items...)
			settled = st.gen > afterGen
		}
		c.diagMu.Unlock()
		return cp, settled, nil
	case <-timer.C:
		c.diagMu.Lock()
		var cp []Diagnostic
		settled := false
		if st, ok := c.diags[uri]; ok {
			cp = append([]Diagnostic(nil), st.items...)
			settled = st.gen > afterGen
		}
		c.diagMu.Unlock()
		return cp, settled, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-c.doneCh:
		c.pendingMu.Lock()
		err := c.closeErr
		c.pendingMu.Unlock()
		if err == nil {
			err = errors.New("LSP server exited while waiting for diagnostics")
		}
		return nil, false, err
	}
}

// Close gracefully shuts down the LSP server (shutdown + exit) and force-kills its process group if needed.
func (c *Client) Close(ctx context.Context) {
	c.closeOnce.Do(func() {
		if c.Alive() {
			shutCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			_ = c.Call(shutCtx, "shutdown", nil, nil)
			cancel()
			_ = c.Notify("exit", nil)
		}
		_ = c.stdin.Close()
		c.markClosed(errors.New("LSP client closed"))

		timer := time.NewTimer(1500 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-c.procDoneCh:
		case <-timer.C:
			if c.cmd.Process != nil {
				_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
			}
			select {
			case <-c.procDoneCh:
			case <-time.After(1 * time.Second):
			}
		}
	})
}

func (c *Client) writePayload(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeMessage(c.stdin, payload)
}

func (c *Client) diagGeneration(uri string) uint64 {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	if st, ok := c.diags[uri]; ok {
		return st.gen
	}
	return 0
}

func (c *Client) readLoop(stdout io.ReadCloser) {
	defer stdout.Close()
	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		body, err := readMessage(br, MaxMessageBytes)
		if err != nil {
			c.markClosed(fmt.Errorf("LSP read loop ended: %w", err))
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			if c.logger != nil {
				c.logger.Warn("ignoring malformed LSP JSON-RPC frame", "error", err)
			}
			continue
		}

		hasID := len(bytes.TrimSpace(msg.ID)) > 0 && string(bytes.TrimSpace(msg.ID)) != "null"
		switch {
		case hasID && msg.Method == "":
			// Response to one of our requests.
			idKey := canonicalIDKey(msg.ID)
			c.pendingMu.Lock()
			ch, ok := c.pending[idKey]
			if ok {
				delete(c.pending, idKey)
			}
			c.pendingMu.Unlock()
			if ok {
				var res rpcResult
				if msg.Error != nil {
					res.err = msg.Error
				} else {
					res.result = msg.Result
				}
				ch <- res
			}

		case hasID && msg.Method != "":
			// Server-to-client request: reply promptly so servers don't block.
			go c.handleServerRequest(msg.ID, msg.Method, msg.Params)

		case !hasID && msg.Method != "":
			// Notification from server.
			if msg.Method == "textDocument/publishDiagnostics" {
				c.handlePublishDiagnostics(msg.Params)
			}
		}
	}
}

func (c *Client) handleServerRequest(id json.RawMessage, method string, params json.RawMessage) {
	var result any
	if method == "workspace/configuration" {
		var cfgParams struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(params, &cfgParams)
		arr := make([]any, len(cfgParams.Items))
		result = arr
	}
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"result":  result,
	}
	if payload, err := json.Marshal(resp); err == nil {
		_ = c.writePayload(payload)
	}
}

func (c *Client) handlePublishDiagnostics(raw json.RawMessage) {
	var params PublishDiagnosticsParams
	if err := json.Unmarshal(raw, &params); err != nil || params.URI == "" {
		return
	}
	// Canonicalize URI if it maps inside /workspace; ignore outside-workspace URIs.
	rel, err := URIToRelPath(params.URI)
	if err != nil {
		return
	}
	canonURI, err := RelPathToURI(rel)
	if err != nil {
		return
	}

	c.diagMu.Lock()
	st, ok := c.diags[canonURI]
	if !ok {
		st = &diagState{}
		c.diags[canonURI] = st
	}
	st.gen++
	st.items = append([]Diagnostic(nil), params.Diagnostics...)
	if waiters := c.diagWaiters[canonURI]; len(waiters) > 0 {
		for ch := range waiters {
			close(ch)
		}
		delete(c.diagWaiters, canonURI)
	}
	c.diagMu.Unlock()
}

func (c *Client) drainStderr(stderr io.ReadCloser) {
	defer stderr.Close()
	buf := make([]byte, 4096)
	for {
		n, err := stderr.Read(buf)
		if n > 0 {
			c.stderrMu.Lock()
			c.stderrBuf = append(c.stderrBuf, buf[:n]...)
			if len(c.stderrBuf) > maxStderrTailBytes {
				c.stderrBuf = append([]byte(nil), c.stderrBuf[len(c.stderrBuf)-maxStderrTailBytes:]...)
			}
			c.stderrMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) waitProc() {
	err := c.cmd.Wait()
	if err != nil {
		c.markClosed(fmt.Errorf("LSP server exited: %w", err))
	} else {
		c.markClosed(errors.New("LSP server exited"))
	}
	close(c.procDoneCh)
}

func (c *Client) markClosed(err error) {
	c.doneOnce.Do(func() {
		c.pendingMu.Lock()
		c.closed = true
		c.closeErr = err
		for id, ch := range c.pending {
			ch <- rpcResult{err: err}
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
		close(c.doneCh)
	})
}

func canonicalIDKey(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return trimmed
}

func readWorkspaceFileSafe(wsWorkDir, cleanPath string, maxBytes int64) ([]byte, error) {
	root, err := os.OpenRoot(wsWorkDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()

	info, err := root.Lstat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", cleanPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to read symlink %q", cleanPath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%q is a directory", cleanPath)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("file %q (%d bytes) exceeds LSP max document size (%d)", cleanPath, info.Size(), maxBytes)
	}

	f, err := root.Open(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", cleanPath, err)
	}
	defer f.Close()

	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", cleanPath, err)
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("file %q exceeds LSP max document size (%d)", cleanPath, maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(f)
}
