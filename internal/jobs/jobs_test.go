package jobs

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/workspace"
)

// TestMain allows the test binary itself to act as the detached `exec-job` supervisor.
func TestMain(m *testing.M) {
	if len(os.Args) >= 2 && os.Args[1] == "exec-job" {
		fs := flag.NewFlagSet("exec-job", flag.ExitOnError)
		jobDir := fs.String("job-dir", "", "")
		secretEnvStdin := fs.Bool("secret-env-stdin", false, "")
		_ = fs.Parse(os.Args[2:])
		var secretEnv map[string]string
		if *secretEnvStdin {
			var err error
			secretEnv, err = ReadSecretEnv(os.Stdin)
			if err != nil {
				os.Exit(1)
			}
		}
		if err := RunSupervisorWithSecrets(*jobDir, secretEnv); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func requireBwrap(t *testing.T) {
	t.Helper()
	cmd := exec.Command("/usr/bin/bwrap", "--ro-bind", "/usr", "/usr", "--ro-bind", "/bin", "/bin", "--ro-bind", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64", "--proc", "/proc", "--dev", "/dev", "--unshare-pid", "--die-with-parent", "/bin/true")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("bwrap not usable in this environment: %v (%s)", err, string(out))
	}
}

func newTestJobHarness(t *testing.T, maxOutBytes int64) (*config.Config, *workspace.Manager, *Manager, string) {
	t.Helper()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(stateDir, "origin.token")
	if err := os.WriteFile(tokenFile, []byte("SUPER_SECRET_ORIGIN_BEARER_TOKEN_1234567890\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      tokenFile,
		StateDir:       stateDir,
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		BwrapPath:      "/usr/bin/bwrap",
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {
				Runtime:                  config.RuntimeHost,
				SharedCaches:             []string{"uv", "pnpm"},
				DefaultJobTimeoutSeconds: 30,
				MaxJobTimeoutSeconds:     60,
				MaxOutputBytes:           maxOutBytes,
				MaxConcurrentJobs:        4,
			},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatalf("config validate: %v", err)
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		t.Fatalf("workspace.NewManager: %v", err)
	}
	jobMgr, err := NewManager(cfg, wsMgr)
	if err != nil {
		t.Fatalf("jobs.NewManager: %v", err)
	}
	return cfg, wsMgr, jobMgr, tmp
}

func TestBwrapIsolationEnvScrubbingAndStateInvisibility(t *testing.T) {
	requireBwrap(t)
	cfg, wsMgr, jobMgr, _ := newTestJobHarness(t, 64*1024)

	if _, err := wsMgr.Create("ws-a", "default"); err != nil {
		t.Fatal(err)
	}
	wsB, err := wsMgr.Create("ws-b", "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsB.WorkDir, "secret-b.txt"), []byte("WS_B_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Inject a secret into the parent process env to verify scrubbing.
	t.Setenv("SANDBOX_PARENT_SECRET", "DO_NOT_LEAK")

	script := strings.Join([]string{
		"set -e",
		`echo "PWD=$(pwd)"`,
		`echo "HOME=$HOME"`,
		`echo "TMPDIR=$TMPDIR"`,
		`echo "UV=$UV_CACHE_DIR"`,
		`echo "LEAK=${SANDBOX_PARENT_SECRET:-none}"`,
		`echo "CUSTOM=$CUSTOM_VAR"`,
		`test ! -e ` + cfg.StateDir + ` && echo "STATE_HIDDEN=yes"`,
		`test ! -e ` + cfg.TokenFile + ` && echo "TOKEN_HIDDEN=yes"`,
		`test ! -e ` + wsB.WorkDir + ` && echo "OTHER_WS_HIDDEN=yes"`,
		`echo cached > "$UV_CACHE_DIR/test.marker"`,
		`echo hello > /workspace/out.txt`,
	}, "\n")

	meta, reused, err := jobMgr.StartJob(StartRequest{
		Workspace: "ws-a",
		Command:   script,
		Env:       map[string]string{"CUSTOM_VAR": "ok123"},
	})
	if err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	if reused {
		t.Fatal("expected fresh job")
	}

	view, err := jobMgr.GetJob(context.Background(), GetRequest{
		Workspace:   "ws-a",
		JobID:       meta.JobID,
		WaitSeconds: 10,
	})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if view.Status != StatusSucceeded {
		t.Fatalf("expected succeeded, got %s (err=%s, stderr=%q, stdout=%q)", view.Status, view.Error, view.Stderr, view.Stdout)
	}
	for _, want := range []string{
		"PWD=/workspace",
		"HOME=/home/sandbox",
		"TMPDIR=/tmp",
		"UV=/cache/uv",
		"LEAK=none",
		"CUSTOM=ok123",
		"STATE_HIDDEN=yes",
		"TOKEN_HIDDEN=yes",
		"OTHER_WS_HIDDEN=yes",
	} {
		if !strings.Contains(view.Stdout, want) {
			t.Fatalf("stdout missing %q:\n%s", want, view.Stdout)
		}
	}

	// Verify shared cache write persisted on host cache dir.
	if _, err := os.Stat(filepath.Join(cfg.CacheDir, "uv", "test.marker")); err != nil {
		t.Fatalf("expected shared uv cache marker on host: %v", err)
	}
}

func TestJobTimeoutCancelTruncationIdempotencyAndRecovery(t *testing.T) {
	requireBwrap(t)
	cfg, wsMgr, jobMgr, _ := newTestJobHarness(t, 128) // Small output cap (128 bytes) to test truncation.

	if _, err := wsMgr.Create("ws-ops", "default"); err != nil {
		t.Fatal(err)
	}

	// 1. Output truncation + incremental offset reading.
	metaTrunc, _, err := jobMgr.StartJob(StartRequest{
		Workspace: "ws-ops",
		Command:   `i=0; while [ $i -lt 50 ]; do printf "0123456789"; i=$((i+1)); done`,
	})
	if err != nil {
		t.Fatalf("StartJob trunc: %v", err)
	}
	v1, err := jobMgr.GetJob(context.Background(), GetRequest{
		Workspace:    "ws-ops",
		JobID:        metaTrunc.JobID,
		WaitSeconds:  10,
		StdoutOffset: 0,
		MaxBytes:     64,
	})
	if err != nil {
		t.Fatalf("GetJob v1: %v", err)
	}
	if v1.Status != StatusSucceeded || !v1.StdoutTruncated || v1.StdoutTotalBytes != 128 || len(v1.Stdout) != 64 || !v1.StdoutMore {
		t.Fatalf("unexpected v1: %+v", v1)
	}
	v2, err := jobMgr.GetJob(context.Background(), GetRequest{
		Workspace:    "ws-ops",
		JobID:        metaTrunc.JobID,
		StdoutOffset: v1.NextStdoutOffset,
		MaxBytes:     64,
	})
	if err != nil {
		t.Fatalf("GetJob v2: %v", err)
	}
	if len(v2.Stdout) != 64 || v2.StdoutMore || v2.NextStdoutOffset != 128 {
		t.Fatalf("unexpected v2: %+v", v2)
	}

	// 2. Idempotency key returns existing job without starting a duplicate.
	mA, reusedA, err := jobMgr.StartJob(StartRequest{
		Workspace:      "ws-ops",
		Command:        "echo idem",
		IdempotencyKey: "req-42",
	})
	if err != nil || reusedA {
		t.Fatalf("first idempotent start: reused=%v err=%v", reusedA, err)
	}
	mB, reusedB, err := jobMgr.StartJob(StartRequest{
		Workspace:      "ws-ops",
		Command:        "echo idem",
		IdempotencyKey: "req-42",
	})
	if err != nil || !reusedB || mB.JobID != mA.JobID {
		t.Fatalf("second idempotent start: reused=%v idA=%s idB=%s err=%v", reusedB, mA.JobID, mB.JobID, err)
	}

	// 3. Timeout enforcement.
	mTime, _, err := jobMgr.StartJob(StartRequest{
		Workspace:      "ws-ops",
		Command:        "sleep 30",
		TimeoutSeconds: 1,
	})
	if err != nil {
		t.Fatalf("StartJob timeout: %v", err)
	}
	vTime, err := jobMgr.GetJob(context.Background(), GetRequest{
		Workspace:   "ws-ops",
		JobID:       mTime.JobID,
		WaitSeconds: 10,
	})
	if err != nil {
		t.Fatalf("GetJob timeout: %v", err)
	}
	if vTime.Status != StatusTimedOut {
		t.Fatalf("expected timed_out, got %s (err=%s)", vTime.Status, vTime.Error)
	}

	// 4. Cancel running job.
	mCancel, _, err := jobMgr.StartJob(StartRequest{
		Workspace: "ws-ops",
		Command:   "sleep 30",
	})
	if err != nil {
		t.Fatalf("StartJob cancel: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	canceledMeta, err := jobMgr.CancelJob("ws-ops", mCancel.JobID)
	if err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	if canceledMeta.Status != StatusCanceled {
		t.Fatalf("expected canceled, got %s", canceledMeta.Status)
	}

	// 5. Detached job survives Manager restart (new Manager instance reads state_dir).
	mSurvive, _, err := jobMgr.StartJob(StartRequest{
		Workspace: "ws-ops",
		Command:   "sleep 1; echo survived-restart",
	})
	if err != nil {
		t.Fatalf("StartJob survive: %v", err)
	}
	restartedMgr, err := NewManager(cfg, wsMgr)
	if err != nil {
		t.Fatalf("restarted NewManager: %v", err)
	}
	vSurvive, err := restartedMgr.GetJob(context.Background(), GetRequest{
		Workspace:   "ws-ops",
		JobID:       mSurvive.JobID,
		WaitSeconds: 10,
	})
	if err != nil {
		t.Fatalf("restarted GetJob: %v", err)
	}
	if vSurvive.Status != StatusSucceeded || !strings.Contains(vSurvive.Stdout, "survived-restart") {
		t.Fatalf("expected survived-restart succeeded, got %+v", vSurvive)
	}

	// 6. Orphaned job reconciliation (dead supervisor PID marked failed).
	orphanID := "job_9999999999999_dead01"
	orphanDir := filepath.Join(cfg.StateDir, "jobs", orphanID)
	if err := os.MkdirAll(orphanDir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphanMeta := &JobMeta{
		JobID:         orphanID,
		Workspace:     "ws-ops",
		Profile:       "default",
		Status:        StatusRunning,
		SupervisorPID: 99999999, // Nonexistent PID
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeJSONAtomic(filepath.Join(orphanDir, "meta.json"), orphanMeta); err != nil {
		t.Fatal(err)
	}
	vOrphan, err := restartedMgr.GetJob(context.Background(), GetRequest{
		Workspace: "ws-ops",
		JobID:     orphanID,
	})
	if err != nil {
		t.Fatalf("GetJob orphan: %v", err)
	}
	if vOrphan.Status != StatusFailed || !strings.Contains(vOrphan.Error, "supervisor process exited") {
		t.Fatalf("expected reconciled failed orphan, got %+v", vOrphan)
	}
}
