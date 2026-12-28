package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Event represents a structured audit log entry written to state_dir/audit.jsonl.
type Event struct {
	Timestamp string         `json:"ts"`
	Action    string         `json:"action"`
	Workspace string         `json:"workspace,omitempty"`
	JobID     string         `json:"job_id,omitempty"`
	Outcome   string         `json:"outcome"`
	Error     string         `json:"error,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

// Logger writes append-only JSONL audit records.
type Logger struct {
	mu   sync.Mutex
	path string
}

// NewLogger creates an audit logger targeting stateDir/audit.jsonl.
func NewLogger(stateDir string) (*Logger, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %q: %w", stateDir, err)
	}
	return &Logger{
		path: filepath.Join(stateDir, "audit.jsonl"),
	}, nil
}

// Log appends a single event line to the audit log.
func (l *Logger) Log(ev Event) {
	if l == nil {
		return
	}
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	line = append(line, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
}
