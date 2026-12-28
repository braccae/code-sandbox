package lsp

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/braccae/code-sandbox/internal/workspace"
)

const (
	// WorkspaceRootPath is the mount point of a workspace inside the LSP bwrap sandbox.
	WorkspaceRootPath = "/workspace"
	// WorkspaceRootURI is the LSP rootUri and workspaceFolders URI for all sessions.
	WorkspaceRootURI = "file:///workspace"
)

// RelPathToURI converts a workspace-relative path into a file:///workspace/... URI.
// Traversal attempts, absolute paths, and null bytes are rejected.
func RelPathToURI(relPath string) (string, error) {
	clean, err := workspace.CleanRelPath(relPath, false)
	if err != nil {
		return "", err
	}
	parts := strings.Split(clean, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return WorkspaceRootURI + "/" + strings.Join(parts, "/"), nil
}

// URIToRelPath converts a file:///workspace/... URI back into a clean workspace-relative path.
// Any URI outside /workspace, non-file scheme, non-empty host, or path traversal is rejected.
func URIToRelPath(rawURI string) (string, error) {
	if strings.TrimSpace(rawURI) == "" {
		return "", errors.New("empty URI")
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return "", fmt.Errorf("invalid URI %q: %w", rawURI, err)
	}
	if u.Scheme != "file" {
		return "", fmt.Errorf("unsupported URI scheme %q", u.Scheme)
	}
	if u.Host != "" {
		return "", fmt.Errorf("URI host %q not allowed", u.Host)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("URI %q must not contain query or fragment", rawURI)
	}

	p := u.Path
	if strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("URI %q contains invalid characters", rawURI)
	}
	// Reject explicit traversal segments before cleaning as defense in depth.
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("URI %q escapes workspace root", rawURI)
		}
	}

	cleaned := path.Clean(p)
	prefix := WorkspaceRootPath + "/"
	if !strings.HasPrefix(cleaned, prefix) {
		return "", fmt.Errorf("URI %q is outside %s", rawURI, WorkspaceRootPath)
	}
	rel := strings.TrimPrefix(cleaned, prefix)
	return workspace.CleanRelPath(rel, false)
}
