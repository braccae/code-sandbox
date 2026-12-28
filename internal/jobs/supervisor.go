package jobs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// cappedFileWriter writes up to maxBytes into f and drops any excess while recording truncation.
type cappedFileWriter struct {
	mu        sync.Mutex
	f         *os.File
	maxBytes  int64
	written   int64
	truncated bool
}

func (w *cappedFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	origLen := len(p)
	if w.written >= w.maxBytes {
		w.truncated = true
		return origLen, nil
	}
	rem := w.maxBytes - w.written
	toWrite := p
	if int64(len(toWrite)) > rem {
		toWrite = toWrite[:rem]
		w.truncated = true
	}
	n, err := w.f.Write(toWrite)
	w.written += int64(n)
	if err != nil {
		return n, err
	}
	return origLen, nil
}

func (w *cappedFileWriter) stats() (int64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written, w.truncated
}

// RunSupervisor executes a single detached job specified in <jobDir>/spec.json.
// It is invoked as `sandbox-mcp exec-job --job-dir <path>` in its own session (Setsid: true),
// allowing jobs to survive HTTP request return and sandbox-mcp service restarts.
func RunSupervisor(jobDir string) error {
	specPath := filepath.Join(jobDir, "spec.json")
	metaPath := filepath.Join(jobDir, "meta.json")

	var spec JobSpec
	if err := readJSONFile(specPath, &spec); err != nil {
		return fmt.Errorf("read spec.json: %w", err)
	}
	var meta JobMeta
	if err := readJSONFile(metaPath, &meta); err != nil {
		// Initialize minimal metadata if missing.
		meta = JobMeta{
			JobID:          spec.JobID,
			Workspace:      spec.Workspace,
			Profile:        spec.Profile,
			CreatedAt:      time.Now().UTC().Format(time.RFC3339),
			TimeoutSeconds: spec.TimeoutSeconds,
			MaxOutputBytes: spec.MaxOutputBytes,
		}
	}

	meta.SupervisorPID = os.Getpid()
	meta.Status = StatusRunning
	meta.StartedAt = time.Now().UTC().Format(time.RFC3339)
	if err := writeJSONAtomic(metaPath, &meta); err != nil {
		return fmt.Errorf("write running meta.json: %w", err)
	}

	stdoutFile, err := os.OpenFile(filepath.Join(jobDir, "stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return failMeta(metaPath, &meta, fmt.Errorf("open stdout.log: %w", err))
	}
	defer stdoutFile.Close()

	stderrFile, err := os.OpenFile(filepath.Join(jobDir, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return failMeta(metaPath, &meta, fmt.Errorf("open stderr.log: %w", err))
	}
	defer stderrFile.Close()

	maxOut := spec.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = 1024 * 1024
	}
	outWriter := &cappedFileWriter{f: stdoutFile, maxBytes: maxOut}
	errWriter := &cappedFileWriter{f: stderrFile, maxBytes: maxOut}

	cmd := exec.Command(spec.Command.Path, spec.Command.Args...)
	cmd.Env = spec.Command.Env
	cmd.Stdin = nil
	cmd.Stdout = outWriter
	cmd.Stderr = errWriter
	// Put the sandbox child in its own process group so cancel/timeout cleanly kills the whole tree.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if err := cmd.Start(); err != nil {
		// Fail closed: never attempt a direct unsandboxed fallback.
		return failMeta(metaPath, &meta, fmt.Errorf("start sandboxed command failed (fail-closed): %w", err))
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	var timer *time.Timer
	var timeoutCh <-chan time.Time
	if spec.TimeoutSeconds > 0 {
		timer = time.NewTimer(time.Duration(spec.TimeoutSeconds) * time.Second)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	var (
		waitErr  error
		canceled bool
		timedOut bool
	)

	select {
	case waitErr = <-waitCh:
	case <-sigCh:
		canceled = true
		terminateProcessGroup(cmd.Process.Pid, waitCh, &waitErr)
	case <-timeoutCh:
		timedOut = true
		terminateProcessGroup(cmd.Process.Pid, waitCh, &waitErr)
	}

	outBytes, outTrunc := outWriter.stats()
	errBytes, errTrunc := errWriter.stats()
	meta.StdoutBytes = outBytes
	meta.StderrBytes = errBytes
	meta.StdoutTruncated = outTrunc
	meta.StderrTruncated = errTrunc
	meta.FinishedAt = time.Now().UTC().Format(time.RFC3339)

	switch {
	case canceled:
		meta.Status = StatusCanceled
		meta.Error = "job canceled"
	case timedOut:
		meta.Status = StatusTimedOut
		meta.Error = fmt.Sprintf("job timed out after %ds", spec.TimeoutSeconds)
	case waitErr == nil:
		code := 0
		meta.ExitCode = &code
		meta.Status = StatusSucceeded
	default:
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
				if ws.Signaled() {
					meta.Signal = ws.Signal().String()
				}
				code := ws.ExitStatus()
				meta.ExitCode = &code
			}
			meta.Status = StatusFailed
			meta.Error = waitErr.Error()
		} else {
			meta.Status = StatusFailed
			meta.Error = waitErr.Error()
		}
	}

	if err := writeJSONAtomic(metaPath, &meta); err != nil {
		return fmt.Errorf("write final meta.json: %w", err)
	}
	return nil
}

func terminateProcessGroup(pid int, waitCh <-chan error, waitErrOut *error) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case err := <-waitCh:
		*waitErrOut = err
		return
	case <-time.After(2 * time.Second):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case err := <-waitCh:
		*waitErrOut = err
	case <-time.After(3 * time.Second):
	}
}

func failMeta(metaPath string, meta *JobMeta, err error) error {
	meta.Status = StatusFailed
	meta.Error = err.Error()
	meta.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	_ = writeJSONAtomic(metaPath, meta)
	return err
}

// readLogSlice reads up to maxBytes from path starting at offset.
func readLogSlice(path string, offset, maxBytes int64) (content string, nextOffset, total int64, more bool, err error) {
	if offset < 0 {
		offset = 0
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", offset, 0, false, nil
		}
		return "", offset, 0, false, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", offset, 0, false, err
	}
	total = info.Size()
	if offset > total {
		offset = total
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return "", offset, total, false, err
		}
	}
	buf := make([]byte, maxBytes)
	n, rerr := io.ReadFull(f, buf)
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return "", offset, total, false, rerr
	}
	nextOffset = offset + int64(n)
	return string(buf[:n]), nextOffset, total, nextOffset < total, nil
}
