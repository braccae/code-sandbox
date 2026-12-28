package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/braccae/code-sandbox/internal/audit"
	"github.com/braccae/code-sandbox/internal/auth"
	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/jobs"
	"github.com/braccae/code-sandbox/internal/lsp"
	"github.com/braccae/code-sandbox/internal/mcpserver"
	"github.com/braccae/code-sandbox/internal/openbao"
	"github.com/braccae/code-sandbox/internal/workspace"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	subcmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch subcmd {
	case "serve":
		err = cmdServe(args)
	case "exec-job":
		err = cmdExecJob(args)
	case "token-gen":
		err = cmdTokenGen(args)
	case "validate-config":
		err = cmdValidateConfig(args)
	case "workspace-export":
		err = cmdWorkspaceExport(args)
	case "workspace-import":
		err = cmdWorkspaceImport(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", subcmd)
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `sandbox-mcp - Unprivileged coding sandbox MCP server

Usage:
  sandbox-mcp serve --config <path>
  sandbox-mcp exec-job --job-dir <path>
  sandbox-mcp token-gen [--out <path>]
  sandbox-mcp validate-config --config <path>
  sandbox-mcp workspace-export --config <path> --workspace <name> --out <archive.tar.gz>
  sandbox-mcp workspace-import --config <path> --workspace <name> --in <archive.tar.gz> [--profile <name>]`)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", "/etc/sandbox-mcp/config.json", "Path to config JSON file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	token, err := auth.LoadTokenFile(cfg.TokenFile)
	if err != nil {
		return err
	}
	auditor, err := audit.NewLogger(cfg.StateDir)
	if err != nil {
		return err
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		return err
	}
	jobMgr, err := jobs.NewManager(cfg, wsMgr)
	if err != nil {
		return err
	}
	defer jobMgr.Close()
	jobMgr.SetAuditor(auditor)
	if cfg.OpenBao != nil && cfg.OpenBao.Enabled {
		obClient, err := openbao.NewClient(cfg.OpenBao, logger)
		if err != nil {
			return fmt.Errorf("init openbao client: %w", err)
		}
		jobMgr.SetSecretProvider(obClient)
		logger.Info("openbao ephemeral secret injection enabled", "address", cfg.OpenBao.Address)
	}
	srv, err := mcpserver.New(cfg, token, wsMgr, jobMgr, auditor, logger)
	if err != nil {
		return err
	}
	if cfg.LSP != nil && cfg.LSP.Enabled {
		lspMgr, err := lsp.NewManager(cfg, wsMgr, logger)
		if err != nil {
			return fmt.Errorf("init lsp manager: %w", err)
		}
		defer lspMgr.Close()
		srv.SetLSPManager(lspMgr)
		logger.Info("LSP tools enabled", "max_sessions", cfg.LSP.MaxSessions, "idle_timeout_seconds", cfg.LSP.IdleTimeoutSeconds)
	}

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      45 * time.Second, // > max_job_wait_seconds (20s), < Cloudflare 60s timeout
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting sandbox-mcp server", "listen_addr", cfg.ListenAddr, "default_profile", cfg.DefaultProfile)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down sandbox-mcp server (detached jobs continue running)")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	}
}

func cmdExecJob(args []string) error {
	fs := flag.NewFlagSet("exec-job", flag.ContinueOnError)
	jobDir := fs.String("job-dir", "", "Path to job state directory containing spec.json")
	secretEnvStdin := fs.Bool("secret-env-stdin", false, "Read ephemeral secret env JSON map from stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *jobDir == "" {
		return errors.New("--job-dir is required")
	}
	var secretEnv map[string]string
	if *secretEnvStdin {
		var err error
		secretEnv, err = jobs.ReadSecretEnv(os.Stdin)
		if err != nil {
			return err
		}
	}
	return jobs.RunSupervisorWithSecrets(*jobDir, secretEnv)
}

func cmdTokenGen(args []string) error {
	fs := flag.NewFlagSet("token-gen", flag.ContinueOnError)
	outPath := fs.String("out", "", "Optional output file path (written with mode 0600)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	token, err := auth.GenerateToken()
	if err != nil {
		return err
	}
	if *outPath == "" {
		fmt.Println(token)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(*outPath, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote 256-bit bearer token to %s (mode 0600)\n", *outPath)
	return nil
}

func cmdValidateConfig(args []string) error {
	fs := flag.NewFlagSet("validate-config", flag.ContinueOnError)
	cfgPath := fs.String("config", "/etc/sandbox-mcp/config.json", "Path to config JSON file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if _, err := auth.LoadTokenFile(cfg.TokenFile); err != nil {
		return fmt.Errorf("config valid, but token_file check failed: %w", err)
	}
	if err := openbao.ValidateCredentialFiles(cfg.OpenBao); err != nil {
		return fmt.Errorf("config valid, but openbao credential check failed: %w", err)
	}
	fmt.Printf("config OK: listen=%s default_profile=%s profiles=%d\n", cfg.ListenAddr, cfg.DefaultProfile, len(cfg.Profiles))
	return nil
}

func cmdWorkspaceExport(args []string) error {
	fset := flag.NewFlagSet("workspace-export", flag.ContinueOnError)
	cfgPath := fset.String("config", "/etc/sandbox-mcp/config.json", "Path to config JSON file")
	wsName := fset.String("workspace", "", "Workspace name to export")
	outPath := fset.String("out", "", "Output .tar.gz path")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if *wsName == "" || *outPath == "" {
		return errors.New("--workspace and --out are required")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		return err
	}
	meta, _, err := wsMgr.Get(*wsName)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(meta.WorkDir)
	if err != nil {
		return err
	}
	defer root.Close()

	outFile, err := os.OpenFile(*outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer outFile.Close()

	gz := gzip.NewWriter(outFile)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()

	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == "." {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			// Skip symlinks on export to avoid leaking host paths or broken links.
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = p
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := root.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "exported workspace %q to %s\n", *wsName, *outPath)
	return nil
}

func cmdWorkspaceImport(args []string) error {
	fset := flag.NewFlagSet("workspace-import", flag.ContinueOnError)
	cfgPath := fset.String("config", "/etc/sandbox-mcp/config.json", "Path to config JSON file")
	wsName := fset.String("workspace", "", "Workspace name to import into (created if missing)")
	profile := fset.String("profile", "", "Profile name if creating a new workspace")
	inPath := fset.String("in", "", "Input .tar.gz path")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if *wsName == "" || *inPath == "" {
		return errors.New("--workspace and --in are required")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	wsMgr, err := workspace.NewManager(cfg)
	if err != nil {
		return err
	}
	meta, _, err := wsMgr.Get(*wsName)
	if err != nil {
		meta, err = wsMgr.Create(*wsName, *profile)
		if err != nil {
			return err
		}
	}

	inFile, err := os.Open(*inPath)
	if err != nil {
		return err
	}
	defer inFile.Close()
	gz, err := gzip.NewReader(inFile)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	root, err := os.OpenRoot(meta.WorkDir)
	if err != nil {
		return err
	}
	defer root.Close()

	const maxImportFileBytes = 100 * 1024 * 1024
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name == "" || name == "." {
			continue
		}
		clean, err := workspace.CleanRelPath(name, false)
		if err != nil {
			return fmt.Errorf("unsafe archive entry %q: %w", hdr.Name, err)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(clean, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size > maxImportFileBytes {
				return fmt.Errorf("archive entry %q exceeds max import size", clean)
			}
			dir := path.Dir(clean)
			if dir != "." {
				if err := root.MkdirAll(dir, 0o755); err != nil {
					return err
				}
			}
			f, err := root.OpenFile(clean, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, io.LimitReader(tr, maxImportFileBytes+1))
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			// Reject symlinks/hardlinks/device nodes in imported archives.
			return fmt.Errorf("unsupported archive entry type %q for %q (only regular files and dirs allowed)", hdr.Typeflag, hdr.Name)
		}
	}
	fmt.Fprintf(os.Stderr, "imported %s into workspace %q\n", *inPath, *wsName)
	return nil
}
