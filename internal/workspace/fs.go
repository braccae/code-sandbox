package workspace

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ReadResult is returned by ReadFile.
type ReadResult struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Offset     int64  `json:"offset"`
	BytesRead  int64  `json:"bytes_read"`
	TotalBytes int64  `json:"total_bytes"`
	NextOffset int64  `json:"next_offset"`
	Truncated  bool   `json:"truncated"`
	EOF        bool   `json:"eof"`
}

// WriteResult is returned by WriteFile.
type WriteResult struct {
	Path         string `json:"path"`
	BytesWritten int    `json:"bytes_written"`
}

// TextEdit specifies a targeted replacement in ApplyPatch.
type TextEdit struct {
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

// PatchResult is returned by ApplyPatch.
type PatchResult struct {
	Path         string `json:"path"`
	EditsApplied int    `json:"edits_applied"`
	BytesWritten int    `json:"bytes_written"`
}

// SearchMatch represents a single matching line in SearchFiles.
type SearchMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// SearchResult is returned by SearchFiles.
type SearchResult struct {
	Matches      []SearchMatch `json:"matches"`
	FilesScanned int           `json:"files_scanned"`
	Truncated    bool          `json:"truncated"`
}

// CleanRelPath validates and normalizes a workspace-relative path.
func CleanRelPath(p string, allowDot bool) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", errors.New("path contains null byte")
	}
	if p == "" {
		if allowDot {
			return ".", nil
		}
		return "", errors.New("path is required")
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be relative to workspace root", p)
	}
	cleaned := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("path %q escapes workspace root", p)
	}
	if cleaned == "." && !allowDot {
		return "", errors.New("path must reference a file, not workspace root")
	}
	return cleaned, nil
}

// ReadFile reads a bounded byte slice from a workspace-relative file using os.Root.
func (m *Manager) ReadFile(wsName, relPath string, offset, limit int64) (*ReadResult, error) {
	meta, _, err := m.Get(wsName)
	if err != nil {
		return nil, err
	}
	cleanPath, err := CleanRelPath(relPath, false)
	if err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, errors.New("offset must be >= 0")
	}
	if limit <= 0 || limit > m.cfg.MaxReadBytes {
		limit = m.cfg.MaxReadBytes
	}

	root, err := os.OpenRoot(meta.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()

	f, err := root.Open(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", cleanPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", cleanPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%q is a directory", cleanPath)
	}
	total := info.Size()
	if offset > total {
		offset = total
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, fmt.Errorf("seek %q: %w", cleanPath, err)
		}
	}

	buf := make([]byte, limit)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read %q: %w", cleanPath, err)
	}
	buf = buf[:n]
	nextOffset := offset + int64(n)
	eof := nextOffset >= total

	return &ReadResult{
		Path:       cleanPath,
		Content:    string(buf),
		Offset:     offset,
		BytesRead:  int64(n),
		TotalBytes: total,
		NextOffset: nextOffset,
		Truncated:  !eof,
		EOF:        eof,
	}, nil
}

// WriteFile writes content to a workspace-relative path using os.Root, rejecting symlink overwrites and escapes.
func (m *Manager) WriteFile(wsName, relPath, content string, createDirs bool) (*WriteResult, error) {
	meta, _, err := m.Get(wsName)
	if err != nil {
		return nil, err
	}
	cleanPath, err := CleanRelPath(relPath, false)
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > m.cfg.MaxWriteBytes {
		return nil, fmt.Errorf("content size %d exceeds max_write_bytes %d", len(content), m.cfg.MaxWriteBytes)
	}

	root, err := os.OpenRoot(meta.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()

	if err := writeFileInRoot(root, cleanPath, []byte(content), createDirs); err != nil {
		return nil, err
	}
	return &WriteResult{
		Path:         cleanPath,
		BytesWritten: len(content),
	}, nil
}

// ApplyPatch applies either targeted text edits or a unified diff to a workspace file using os.Root.
func (m *Manager) ApplyPatch(wsName, relPath string, edits []TextEdit, unifiedDiff string) (*PatchResult, error) {
	meta, _, err := m.Get(wsName)
	if err != nil {
		return nil, err
	}
	cleanPath, err := CleanRelPath(relPath, false)
	if err != nil {
		return nil, err
	}
	if len(edits) == 0 && strings.TrimSpace(unifiedDiff) == "" {
		return nil, errors.New("either edits or unified_diff must be provided")
	}
	if len(edits) > 0 && strings.TrimSpace(unifiedDiff) != "" {
		return nil, errors.New("provide either edits or unified_diff, not both")
	}

	root, err := os.OpenRoot(meta.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()

	// Reject symlinks explicitly before reading/writing.
	if info, err := root.Lstat(cleanPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to patch symlink %q", cleanPath)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%q is a directory", cleanPath)
		}
		if info.Size() > m.cfg.MaxWriteBytes {
			return nil, fmt.Errorf("file %q (%d bytes) exceeds max_write_bytes (%d)", cleanPath, info.Size(), m.cfg.MaxWriteBytes)
		}
	} else {
		return nil, fmt.Errorf("stat %q: %w", cleanPath, err)
	}

	origBytes, err := root.ReadFile(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", cleanPath, err)
	}
	updated := string(origBytes)
	applied := 0

	if len(edits) > 0 {
		for i, ed := range edits {
			if ed.OldText == "" {
				return nil, fmt.Errorf("edit[%d]: old_text must not be empty", i)
			}
			count := strings.Count(updated, ed.OldText)
			if count == 0 {
				return nil, fmt.Errorf("edit[%d]: old_text not found in %q", i, cleanPath)
			}
			if !ed.ReplaceAll && count > 1 {
				return nil, fmt.Errorf("edit[%d]: old_text matched %d times in %q; provide more context or set replace_all=true", i, count, cleanPath)
			}
			if ed.ReplaceAll {
				updated = strings.ReplaceAll(updated, ed.OldText, ed.NewText)
				applied += count
			} else {
				updated = strings.Replace(updated, ed.OldText, ed.NewText, 1)
				applied++
			}
		}
	} else {
		var hunks int
		updated, hunks, err = applyUnifiedDiff(updated, unifiedDiff)
		if err != nil {
			return nil, fmt.Errorf("apply unified_diff to %q: %w", cleanPath, err)
		}
		applied = hunks
	}

	if int64(len(updated)) > m.cfg.MaxWriteBytes {
		return nil, fmt.Errorf("patched file size %d exceeds max_write_bytes %d", len(updated), m.cfg.MaxWriteBytes)
	}
	if err := writeFileInRoot(root, cleanPath, []byte(updated), false); err != nil {
		return nil, err
	}
	return &PatchResult{
		Path:         cleanPath,
		EditsApplied: applied,
		BytesWritten: len(updated),
	}, nil
}

// SearchFiles searches files under a workspace directory using os.Root's fs.FS, never following symlinks outside workspace.
func (m *Manager) SearchFiles(wsName, query, subPath, globPattern string, isRegex, caseSensitive bool, maxMatches int) (*SearchResult, error) {
	meta, _, err := m.Get(wsName)
	if err != nil {
		return nil, err
	}
	if query == "" {
		return nil, errors.New("query is required")
	}
	cleanSub, err := CleanRelPath(subPath, true)
	if err != nil {
		return nil, err
	}
	if maxMatches <= 0 || maxMatches > m.cfg.MaxSearchMatches {
		maxMatches = m.cfg.MaxSearchMatches
	}

	var re *regexp.Regexp
	var needle string
	if isRegex {
		pat := query
		if !caseSensitive {
			pat = "(?i)" + pat
		}
		re, err = regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("invalid regex %q: %w", query, err)
		}
	} else {
		needle = query
		if !caseSensitive {
			needle = strings.ToLower(needle)
		}
	}

	root, err := os.OpenRoot(meta.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()

	rfs := root.FS()
	res := &SearchResult{
		Matches: make([]SearchMatch, 0),
	}

	const maxSearchFileBytes = 2 * 1024 * 1024
	const maxLineDisplay = 400
	errStop := errors.New("match limit reached")

	walkErr := fs.WalkDir(rfs, cleanSub, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		// Never traverse symlinks.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if p != "." && (d.Name() == ".git" || d.Name() == "node_modules") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if globPattern != "" {
			matched, merr := path.Match(globPattern, path.Base(p))
			if merr != nil {
				return fmt.Errorf("invalid glob %q: %w", globPattern, merr)
			}
			if !matched {
				matchedFull, _ := path.Match(globPattern, p)
				if !matchedFull {
					return nil
				}
			}
		}

		info, err := d.Info()
		if err != nil || info.Size() > maxSearchFileBytes {
			return nil
		}

		f, err := root.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()

		// Quick binary check on first 512 bytes.
		var sniff [512]byte
		sn, _ := f.Read(sniff[:])
		if bytes.IndexByte(sniff[:sn], 0) >= 0 {
			return nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil
		}

		res.FilesScanned++
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 512*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			var ok bool
			if isRegex {
				ok = re.MatchString(line)
			} else if caseSensitive {
				ok = strings.Contains(line, needle)
			} else {
				ok = strings.Contains(strings.ToLower(line), needle)
			}
			if ok {
				display := line
				if len(display) > maxLineDisplay {
					display = display[:maxLineDisplay] + "..."
				}
				res.Matches = append(res.Matches, SearchMatch{
					Path: p,
					Line: lineNo,
					Text: display,
				})
				if len(res.Matches) >= maxMatches {
					res.Truncated = true
					return errStop
				}
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return nil, walkErr
	}
	return res, nil
}

func writeFileInRoot(root *os.Root, cleanPath string, data []byte, createDirs bool) error {
	dir := path.Dir(cleanPath)
	if dir != "." && createDirs {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %q: %w", dir, err)
		}
	}
	if info, err := root.Lstat(cleanPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlink %q", cleanPath)
		}
		if info.IsDir() {
			return fmt.Errorf("%q is a directory", cleanPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("lstat %q: %w", cleanPath, err)
	}

	tmpName := fmt.Sprintf(".sandbox-tmp-%d", time.Now().UnixNano())
	tmpPath := tmpName
	if dir != "." {
		tmpPath = path.Join(dir, tmpName)
	}
	f, err := root.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create temp file for %q: %w", cleanPath, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpPath)
		return fmt.Errorf("write %q: %w", cleanPath, err)
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpPath)
		return fmt.Errorf("close %q: %w", cleanPath, err)
	}
	if err := root.Rename(tmpPath, cleanPath); err != nil {
		_ = root.Remove(tmpPath)
		return fmt.Errorf("rename %q: %w", cleanPath, err)
	}
	return nil
}

var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// applyUnifiedDiff applies standard unified diff hunks to a single file's contents.
func applyUnifiedDiff(orig, diff string) (string, int, error) {
	hadTrailingNL := strings.HasSuffix(orig, "\n")
	var origLines []string
	if orig != "" {
		trimmed := strings.TrimSuffix(orig, "\n")
		origLines = strings.Split(trimmed, "\n")
	}

	diffLines := strings.Split(strings.ReplaceAll(diff, "\r\n", "\n"), "\n")
	var out []string
	origIdx := 0
	hunks := 0

	i := 0
	for i < len(diffLines) {
		line := diffLines[i]
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "diff ") || strings.HasPrefix(line, "index ") {
			i++
			continue
		}
		m := hunkHeaderRe.FindStringSubmatch(line)
		if m == nil {
			i++
			continue
		}
		oldStart, err := strconv.Atoi(m[1])
		if err != nil {
			return "", 0, fmt.Errorf("invalid hunk start: %w", err)
		}
		targetIdx := oldStart - 1
		if oldStart == 0 {
			targetIdx = 0
		}
		if targetIdx < origIdx || targetIdx > len(origLines) {
			return "", 0, fmt.Errorf("hunk %d start line %d out of range (cursor=%d, lines=%d)", hunks+1, oldStart, origIdx+1, len(origLines))
		}
		out = append(out, origLines[origIdx:targetIdx]...)
		origIdx = targetIdx
		hunks++
		i++

		for i < len(diffLines) {
			hl := diffLines[i]
			if strings.HasPrefix(hl, "@@ ") || strings.HasPrefix(hl, "diff ") {
				break
			}
			if hl == `\ No newline at end of file` {
				i++
				continue
			}
			if hl == "" {
				// Trailing empty line at end of diff string.
				if i == len(diffLines)-1 {
					i++
					break
				}
				// Empty context line without leading space.
				if origIdx >= len(origLines) || origLines[origIdx] != "" {
					return "", 0, fmt.Errorf("hunk %d context mismatch at line %d", hunks, origIdx+1)
				}
				out = append(out, origLines[origIdx])
				origIdx++
				i++
				continue
			}
			switch hl[0] {
			case ' ':
				expected := hl[1:]
				if origIdx >= len(origLines) || origLines[origIdx] != expected {
					return "", 0, fmt.Errorf("hunk %d context mismatch at line %d", hunks, origIdx+1)
				}
				out = append(out, origLines[origIdx])
				origIdx++
			case '-':
				expected := hl[1:]
				if origIdx >= len(origLines) || origLines[origIdx] != expected {
					return "", 0, fmt.Errorf("hunk %d deletion mismatch at line %d", hunks, origIdx+1)
				}
				origIdx++
			case '+':
				out = append(out, hl[1:])
			default:
				return "", 0, fmt.Errorf("hunk %d unexpected diff prefix %q", hunks, hl[:1])
			}
			i++
		}
	}

	if hunks == 0 {
		return "", 0, errors.New("no valid unified diff hunks found")
	}
	out = append(out, origLines[origIdx:]...)
	res := strings.Join(out, "\n")
	if len(out) > 0 && (hadTrailingNL || strings.HasSuffix(diff, "\n")) {
		res += "\n"
	}
	return res, hunks, nil
}
