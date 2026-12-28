package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/sandbox"
	"github.com/braccae/code-sandbox/internal/workspace"
)

const (
	defaultReadChunkBytes = 64 * 1024
	maxReadChunkBytes     = 256 * 1024
)

// StartRequest specifies parameters for starting an async sandbox job.
type StartRequest struct {
	Workspace      string
	Command        string
	Argv           []string
	Workdir        string
	Env            map[string]string
	TimeoutSeconds int
	IdempotencyKey string
}

// GetRequest specifies parameters for querying job status and incremental output.
type GetRequest struct {
	Workspace    string
	JobID        string
	WaitSeconds  int
	StdoutOffset int64
	StderrOffset int64
	MaxBytes     int64
}

// Manager coordinates detached sandbox jobs, concurrency limits, idempotency, and recovery.
type Manager struct {
	cfg           *config.Config
	wsMgr         *workspace.Manager
	jobsDir       string
	idemDir       string
	supervisorBin string
	supervisorArg []string // optional prefix args before "exec-job" (used in tests)
	mu            sync.Mutex
}

// NewManager creates a job manager, prepares job state dirs, and reconciles any existing jobs.
func NewManager(cfg *config.Config, wsMgr *workspace.Manager) (*Manager, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable: %w", err)
	}
	return NewManagerWithSupervisor(cfg, wsMgr, exe, nil)
}

// NewManagerWithSupervisor creates a job manager with a custom supervisor binary/prefix (useful in tests).
func NewManagerWithSupervisor(cfg *config.Config, wsMgr *workspace.Manager, supervisorBin string, supervisorPrefixArgs []string) (*Manager, error) {
	jobsDir := filepath.Join(cfg.StateDir, "jobs")
	idemDir := filepath.Join(jobsDir, "_idempotency")
	for _, d := range []string{jobsDir, idemDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create jobs dir %q: %w", d, err)
		}
	}
	m := &Manager{
		cfg:           cfg,
		wsMgr:         wsMgr,
		jobsDir:       jobsDir,
		idemDir:       idemDir,
		supervisorBin: supervisorBin,
		supervisorArg: supervisorPrefixArgs,
	}
	m.ReconcileAll()
	return m, nil
}

// StartJob validates the request, enforces concurrency and idempotency, and spawns a detached supervisor.
func (m *Manager) StartJob(req StartRequest) (*JobMeta, bool, error) {
	wsMeta, prof, err := m.wsMgr.Get(req.Workspace)
	if err != nil {
		return nil, false, err
	}

	timeoutSec := req.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = prof.DefaultJobTimeoutSeconds
	}
	if timeoutSec > prof.MaxJobTimeoutSeconds {
		return nil, false, fmt.Errorf("timeout_seconds %d exceeds profile max_job_timeout_seconds %d", timeoutSec, prof.MaxJobTimeoutSeconds)
	}

	cmdSpec, err := sandbox.BuildCommand(m.cfg, wsMeta, prof, sandbox.CommandRequest{
		Command: req.Command,
		Argv:    req.Argv,
		Workdir: req.Workdir,
		Env:     req.Env,
	})
	if err != nil {
		return nil, false, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Idempotent start check.
	var idemPath string
	if key := strings.TrimSpace(req.IdempotencyKey); key != "" {
		sum := sha256.Sum256([]byte(wsMeta.Name + "\x00" + key))
		idemPath = filepath.Join(m.idemDir, hex.EncodeToString(sum[:])+".id")
		if existingBytes, err := os.ReadFile(idemPath); err == nil {
			existingID := strings.TrimSpace(string(existingBytes))
			if existingMeta, err := m.loadAndReconcile(existingID); err == nil && existingMeta.Workspace == wsMeta.Name {
				return existingMeta, true, nil
			}
		}
	}

	// Enforce global and per-workspace concurrency limits.
	globalActive, wsActive := m.countActiveJobsLocked(wsMeta.Name)
	if globalActive >= m.cfg.MaxConcurrentJobs {
		return nil, false, fmt.Errorf("global concurrency limit reached (%d active jobs)", globalActive)
	}
	if wsActive >= prof.MaxConcurrentJobs {
		return nil, false, fmt.Errorf("workspace %q concurrency limit reached (%d active jobs)", wsMeta.Name, wsActive)
	}

	jobID, err := newJobID()
	if err != nil {
		return nil, false, err
	}
	jobDir := filepath.Join(m.jobsDir, jobID)
	if err := os.Mkdir(jobDir, 0o700); err != nil {
		return nil, false, fmt.Errorf("create job dir: %w", err)
	}

	displayCmd := strings.TrimSpace(req.Command)
	if displayCmd == "" {
		displayCmd = strings.Join(req.Argv, " ")
	}
	if len(displayCmd) > 200 {
		displayCmd = displayCmd[:200] + "..."
	}

	spec := &JobSpec{
		JobID:          jobID,
		Workspace:      wsMeta.Name,
		Profile:        wsMeta.Profile,
		Command:        *cmdSpec,
		TimeoutSeconds: timeoutSec,
		MaxOutputBytes: prof.MaxOutputBytes,
	}
	meta := &JobMeta{
		JobID:          jobID,
		Workspace:      wsMeta.Name,
		Profile:        wsMeta.Profile,
		Status:         StatusStarting,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		TimeoutSeconds: timeoutSec,
		MaxOutputBytes: prof.MaxOutputBytes,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		DisplayCommand: displayCmd,
	}

	if err := writeJSONAtomic(filepath.Join(jobDir, "spec.json"), spec); err != nil {
		return nil, false, fmt.Errorf("write spec.json: %w", err)
	}
	if err := writeJSONAtomic(filepath.Join(jobDir, "meta.json"), meta); err != nil {
		return nil, false, fmt.Errorf("write meta.json: %w", err)
	}

	args := append(append([]string{}, m.supervisorArg...), "exec-job", "--job-dir", jobDir)
	supCmd := exec.Command(m.supervisorBin, args...)
	supCmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	supCmd.Stdin = nil
	supCmd.Stdout = nil
	supCmd.Stderr = nil
	supCmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}

	if err := supCmd.Start(); err != nil {
		_ = failMeta(filepath.Join(jobDir, "meta.json"), meta, fmt.Errorf("spawn detached supervisor: %w", err))
		return nil, false, fmt.Errorf("spawn detached supervisor: %w", err)
	}
	pid := supCmd.Process.Pid
	_ = os.WriteFile(filepath.Join(jobDir, "supervisor.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600)
	// Release process handle; supervisor is detached and survives server restart.
	_ = supCmd.Process.Release()

	if idemPath != "" {
		_ = os.WriteFile(idemPath, []byte(jobID+"\n"), 0o600)
	}

	meta.SupervisorPID = pid
	return meta, false, nil
}

// GetJob returns job status and incremental output slices, optionally waiting up to cfg.MaxJobWaitSeconds (<=20s).
func (m *Manager) GetJob(ctx context.Context, req GetRequest) (*JobView, error) {
	if _, _, err := m.wsMgr.Get(req.Workspace); err != nil {
		return nil, err
	}
	if !isValidJobID(req.JobID) {
		return nil, fmt.Errorf("invalid job_id %q", req.JobID)
	}

	waitSec := req.WaitSeconds
	if waitSec < 0 {
		waitSec = 0
	}
	if waitSec > m.cfg.MaxJobWaitSeconds {
		waitSec = m.cfg.MaxJobWaitSeconds
	}
	if waitSec > config.HardMaxJobWaitSec {
		waitSec = config.HardMaxJobWaitSec
	}

	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultReadChunkBytes
	}
	if maxBytes > maxReadChunkBytes {
		maxBytes = maxReadChunkBytes
	}

	meta, err := m.loadAndReconcile(req.JobID)
	if err != nil {
		return nil, err
	}
	if meta.Workspace != req.Workspace {
		return nil, fmt.Errorf("job %q does not belong to workspace %q", req.JobID, req.Workspace)
	}

	if waitSec > 0 && !IsTerminal(meta.Status) {
		deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for !IsTerminal(meta.Status) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ticker.C:
				updated, err := m.loadAndReconcile(req.JobID)
				if err == nil {
					meta = updated
				}
			}
		}
	}

	jobDir := filepath.Join(m.jobsDir, req.JobID)
	stdout, nextOut, totalOut, outMore, err := readLogSlice(filepath.Join(jobDir, "stdout.log"), req.StdoutOffset, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("read stdout.log: %w", err)
	}
	stderr, nextErr, totalErr, errMore, err := readLogSlice(filepath.Join(jobDir, "stderr.log"), req.StderrOffset, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("read stderr.log: %w", err)
	}

	return &JobView{
		JobID:            meta.JobID,
		Workspace:        meta.Workspace,
		Profile:          meta.Profile,
		Status:           meta.Status,
		ExitCode:         meta.ExitCode,
		Signal:           meta.Signal,
		Error:            meta.Error,
		CreatedAt:        meta.CreatedAt,
		StartedAt:        meta.StartedAt,
		FinishedAt:       meta.FinishedAt,
		Stdout:           stdout,
		StdoutOffset:     req.StdoutOffset,
		NextStdoutOffset: nextOut,
		StdoutTotalBytes: totalOut,
		StdoutTruncated:  meta.StdoutTruncated,
		StdoutMore:       outMore,
		Stderr:           stderr,
		StderrOffset:     req.StderrOffset,
		NextStderrOffset: nextErr,
		StderrTotalBytes: totalErr,
		StderrTruncated:  meta.StderrTruncated,
		StderrMore:       errMore,
	}, nil
}

// CancelJob terminates a running job cleanly via its detached supervisor.
func (m *Manager) CancelJob(wsName, jobID string) (*JobMeta, error) {
	if _, _, err := m.wsMgr.Get(wsName); err != nil {
		return nil, err
	}
	if !isValidJobID(jobID) {
		return nil, fmt.Errorf("invalid job_id %q", jobID)
	}

	meta, err := m.loadAndReconcile(jobID)
	if err != nil {
		return nil, err
	}
	if meta.Workspace != wsName {
		return nil, fmt.Errorf("job %q does not belong to workspace %q", jobID, wsName)
	}
	if IsTerminal(meta.Status) {
		return meta, nil
	}

	pid := m.supervisorPID(jobID, meta)
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			updated, err := m.loadAndReconcile(jobID)
			if err == nil && IsTerminal(updated.Status) {
				return updated, nil
			}
		}
		// Force kill supervisor session/group if still alive.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}

	meta.Status = StatusCanceled
	meta.Error = "job canceled"
	meta.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	_ = writeJSONAtomic(filepath.Join(m.jobsDir, jobID, "meta.json"), meta)
	return meta, nil
}

// ListJobs lists jobs belonging to a workspace, newest first.
func (m *Manager) ListJobs(wsName string, limit int) ([]JobSummary, error) {
	if _, _, err := m.wsMgr.Get(wsName); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	entries, err := os.ReadDir(m.jobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []JobSummary
	for _, entry := range entries {
		if !entry.IsDir() || !isValidJobID(entry.Name()) {
			continue
		}
		meta, err := m.loadAndReconcile(entry.Name())
		if err != nil || meta.Workspace != wsName {
			continue
		}
		out = append(out, JobSummary{
			JobID:          meta.JobID,
			Workspace:      meta.Workspace,
			Profile:        meta.Profile,
			Status:         meta.Status,
			ExitCode:       meta.ExitCode,
			CreatedAt:      meta.CreatedAt,
			FinishedAt:     meta.FinishedAt,
			DisplayCommand: meta.DisplayCommand,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].JobID > out[j].JobID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ReconcileAll checks all persisted jobs on startup and marks orphaned supervisors as failed.
func (m *Manager) ReconcileAll() {
	entries, err := os.ReadDir(m.jobsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && isValidJobID(entry.Name()) {
			_, _ = m.loadAndReconcile(entry.Name())
		}
	}
}

func (m *Manager) loadAndReconcile(jobID string) (*JobMeta, error) {
	metaPath := filepath.Join(m.jobsDir, jobID, "meta.json")
	var meta JobMeta
	if err := readJSONFile(metaPath, &meta); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("job %q not found", jobID)
		}
		return nil, fmt.Errorf("read job %q: %w", jobID, err)
	}
	if IsTerminal(meta.Status) {
		return &meta, nil
	}

	pid := m.supervisorPID(jobID, &meta)
	if pid > 0 && !processAlive(pid) {
		// Re-read once in case supervisor wrote final meta.json just before exiting.
		var refreshed JobMeta
		if err := readJSONFile(metaPath, &refreshed); err == nil && IsTerminal(refreshed.Status) {
			return &refreshed, nil
		}
		meta.Status = StatusFailed
		meta.Error = "supervisor process exited unexpectedly"
		meta.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		_ = writeJSONAtomic(metaPath, &meta)
	}
	return &meta, nil
}

func (m *Manager) supervisorPID(jobID string, meta *JobMeta) int {
	if meta.SupervisorPID > 0 {
		return meta.SupervisorPID
	}
	data, err := os.ReadFile(filepath.Join(m.jobsDir, jobID, "supervisor.pid"))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func (m *Manager) countActiveJobsLocked(wsName string) (globalActive, wsActive int) {
	entries, err := os.ReadDir(m.jobsDir)
	if err != nil {
		return 0, 0
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isValidJobID(entry.Name()) {
			continue
		}
		meta, err := m.loadAndReconcile(entry.Name())
		if err != nil || IsTerminal(meta.Status) {
			continue
		}
		globalActive++
		if meta.Workspace == wsName {
			wsActive++
		}
	}
	return globalActive, wsActive
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true
	}
	return false
}

func newJobID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate job id: %w", err)
	}
	return fmt.Sprintf("job_%d_%s", time.Now().UTC().UnixMilli(), hex.EncodeToString(b[:])), nil
}

func isValidJobID(id string) bool {
	if !strings.HasPrefix(id, "job_") || len(id) > 64 {
		return false
	}
	return config.IsValidIdentifier(id)
}
