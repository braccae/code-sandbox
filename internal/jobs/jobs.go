package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/braccae/code-sandbox/internal/sandbox"
)

const (
	StatusStarting  = "starting"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusTimedOut  = "timed_out"
	StatusCanceled  = "canceled"
)

// IsTerminal reports whether a job status is final.
func IsTerminal(status string) bool {
	switch status {
	case StatusSucceeded, StatusFailed, StatusTimedOut, StatusCanceled:
		return true
	default:
		return false
	}
}

// JobSpec is written by Manager to <jobDir>/spec.json and consumed by the detached supervisor.
type JobSpec struct {
	JobID          string              `json:"job_id"`
	Workspace      string              `json:"workspace"`
	Profile        string              `json:"profile"`
	Command        sandbox.CommandSpec `json:"command"`
	TimeoutSeconds int                 `json:"timeout_seconds"`
	MaxOutputBytes int64               `json:"max_output_bytes"`
}

// JobMeta is persisted in <jobDir>/meta.json.
type JobMeta struct {
	JobID           string `json:"job_id"`
	Workspace       string `json:"workspace"`
	Profile         string `json:"profile"`
	Status          string `json:"status"`
	SupervisorPID   int    `json:"supervisor_pid,omitempty"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	Signal          string `json:"signal,omitempty"`
	Error           string `json:"error,omitempty"`
	CreatedAt       string `json:"created_at"`
	StartedAt       string `json:"started_at,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
	TimeoutSeconds  int    `json:"timeout_seconds"`
	MaxOutputBytes  int64  `json:"max_output_bytes"`
	StdoutBytes     int64  `json:"stdout_bytes"`
	StderrBytes     int64  `json:"stderr_bytes"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	IdempotencyKey  string `json:"idempotency_key,omitempty"`
	DisplayCommand  string `json:"display_command,omitempty"`
}

// JobView is returned by job_get with incremental stdout/stderr slices.
type JobView struct {
	JobID            string `json:"job_id"`
	Workspace        string `json:"workspace"`
	Profile          string `json:"profile"`
	Status           string `json:"status"`
	ExitCode         *int   `json:"exit_code,omitempty"`
	Signal           string `json:"signal,omitempty"`
	Error            string `json:"error,omitempty"`
	CreatedAt        string `json:"created_at"`
	StartedAt        string `json:"started_at,omitempty"`
	FinishedAt       string `json:"finished_at,omitempty"`
	Stdout           string `json:"stdout"`
	StdoutOffset     int64  `json:"stdout_offset"`
	NextStdoutOffset int64  `json:"next_stdout_offset"`
	StdoutTotalBytes int64  `json:"stdout_total_bytes"`
	StdoutTruncated  bool   `json:"stdout_truncated"`
	StdoutMore       bool   `json:"stdout_more"`
	Stderr           string `json:"stderr"`
	StderrOffset     int64  `json:"stderr_offset"`
	NextStderrOffset int64  `json:"next_stderr_offset"`
	StderrTotalBytes int64  `json:"stderr_total_bytes"`
	StderrTruncated  bool   `json:"stderr_truncated"`
	StderrMore       bool   `json:"stderr_more"`
}

// JobSummary is returned by job_list.
type JobSummary struct {
	JobID          string `json:"job_id"`
	Workspace      string `json:"workspace"`
	Profile        string `json:"profile"`
	Status         string `json:"status"`
	ExitCode       *int   `json:"exit_code,omitempty"`
	CreatedAt      string `json:"created_at"`
	FinishedAt     string `json:"finished_at,omitempty"`
	DisplayCommand string `json:"display_command,omitempty"`
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func readJSONFile(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}
