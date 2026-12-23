// Command goonstation-builder runs the game build service.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	osexec "os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "time/tzdata" // build defines may use any IANA timezone

	"goonstation-builder/internal/api"
	"goonstation-builder/internal/build"
	"goonstation-builder/internal/config"
	"goonstation-builder/internal/events"
	"goonstation-builder/internal/gitrepo"
	"goonstation-builder/internal/manager"
	"goonstation-builder/internal/objstore"
	"goonstation-builder/internal/sandbox"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	users := sandbox.Users{Isolate: cfg.Isolate, BuildUID: cfg.BuildUID, BuildGID: cfg.BuildGID}
	if err := users.Check(context.Background()); err != nil {
		return err
	}
	if cfg.Isolate {
		logger.Info("build commands run as a separate user", "uid", cfg.BuildUID, "gid", cfg.BuildGID)
	} else {
		logger.Warn("BUILDER_ISOLATE=false: build commands run as the builder and can read its tokens")
	}

	dir := func(name string) string { return filepath.Join(cfg.DataDir, name) }
	// Builder-owned: the build user may read mirrors and runtimes, nothing else.
	for name, perm := range map[string]os.FileMode{
		"": 0o755, "servers": 0o755, "shared-git": 0o755, "runtimes": 0o755,
		"bin": 0o700, "etc": 0o755, "builder-home": 0o700, "builder-tmp": 0o700,
	} {
		if err := users.BuilderDir(dir(name), perm); err != nil {
			return err
		}
	}
	for _, name := range []string{"shared-git", "runtimes"} {
		if err := users.ClaimTree(dir(name), true); err != nil {
			return fmt.Errorf("claim %s: %w", name, err)
		}
	}
	buildDirs, _ := filepath.Glob(filepath.Join(dir("servers"), "*", "builds"))
	for _, d := range buildDirs {
		if err := users.BuilderDir(filepath.Dir(d), 0o755); err != nil {
			return err
		}
		if err := users.ClaimTree(d, false); err != nil {
			return fmt.Errorf("claim %s: %w", d, err)
		}
	}
	// Build-user-owned scratch space.
	for _, name := range []string{"build-home", "build-tmp"} {
		if err := users.PrepareDir(dir(name)); err != nil {
			return err
		}
	}

	// Recreated on every start so it is always the builder's own 0700 file:
	// git (started by the builder, without its capabilities) must be able to
	// execute it, and the build user must not.
	askPass := filepath.Join(dir("bin"), "git-askpass")
	if err := os.Remove(askPass); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(askPass, []byte(gitrepo.AskPassScript), 0o700); err != nil {
		return err
	}

	// Read-only (builder-owned) global git config for the build user.
	buildGitConfig := filepath.Join(dir("etc"), "build-gitconfig")
	if err := os.Remove(buildGitConfig); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(buildGitConfig, []byte(gitrepo.BuildGitConfig), 0o644); err != nil {
		return err
	}

	// Commands never inherit the builder's environment (API token, GitHub
	// token). Build commands run as the build user with their own home.
	path := envOr("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	buildEnv := []string{
		"PATH=" + path,
		"HOME=" + dir("build-home"),
		"LANG=C.UTF-8",
		"TMPDIR=" + dir("build-tmp"),
		"CI=true",
		"GIT_CONFIG_GLOBAL=" + buildGitConfig,
	}
	mirrorEnv := []string{
		"PATH=" + path,
		"HOME=" + dir("builder-home"),
		"LANG=C.UTF-8",
		"TMPDIR=" + dir("builder-tmp"),
	}

	// goonstation's tools/bootstrap/python keeps a virtualenv that it only
	// refreshes when requirements.txt changes. Keying its cache on the Python
	// version means a base image Python upgrade gets a fresh venv instead of a
	// stale one built for the old interpreter.
	pyVersion := pythonVersion()
	logger.Info("detected python", "version", pyVersion)

	httpClient := &http.Client{Timeout: 10 * time.Minute}
	runtimes := &build.Runtimes{
		Dir:            dir("runtimes"),
		ByondBaseURL:   cfg.ByondBaseURL,
		RustgBaseURL:   cfg.RustgBaseURL,
		TracyWriterURL: cfg.TracyWriterURL,
		TmpDir:         dir("builder-tmp"),
		Client:         httpClient,
	}

	// cdnStore stays a nil interface when R2 isn't configured.
	var cdnStore build.CDNStore
	if cfg.R2.Enabled() {
		cdnStore = &objstore.Client{
			Endpoint:  cfg.R2.Endpoint,
			Bucket:    cfg.R2.Bucket,
			AccessKey: cfg.R2.AccessKeyID,
			SecretKey: cfg.R2.SecretAccessKey,
			Region:    cfg.R2.Region,
			// Bounds one object upload; rsc.zip is a few hundred MB.
			HTTP: &http.Client{Timeout: 15 * time.Minute},
		}
		logger.Info("CDN uploads enabled", "endpoint", cfg.R2.Endpoint, "bucket", cfg.R2.Bucket)
	}

	var mgr *manager.Manager
	// killStrays removes processes test-merged code may have left running,
	// when no other build could be affected.
	killStrays := func(b *manager.Build) {
		mgr.IfAlone(b, func() {
			if n, err := users.KillStrays(); err != nil {
				logger.Warn("failed to stop leftover build processes", "err", err)
			} else if n > 0 {
				logger.Warn("stopped leftover build processes", "count", n, "build", b.ID)
			}
		})
	}
	exec := func(ctx context.Context, b *manager.Build, em build.Emitter) events.Event {
		killStrays(b)
		defer killStrays(b)

		serverDir := mgr.ServerDir(b.ServerID)
		bootstrapCache := filepath.Join(serverDir, "bootstrap-cache", "python-"+pyVersion)
		if err := prepareServer(users, serverDir, bootstrapCache); err != nil {
			return events.Event{Status: events.StatusFailed, Error: "prepare server directories: " + err.Error()}
		}
		env := append(append([]string(nil), buildEnv...), "TG_BOOTSTRAP_CACHE="+bootstrapCache)

		p := build.NewPipeline(b.Spec, build.Paths{
			RepoDir:   filepath.Join(serverDir, "repo"),
			BuildDir:  filepath.Join(serverDir, "build"),
			CdnDir:    filepath.Join(serverDir, "buildcdn"),
			SharedGit: dir("shared-git"),
			OutDir:    b.Dir,
			RscDir:    filepath.Join(serverDir, "rsc"),
		}, build.Deps{
			Runtimes: runtimes,
			GitEnv: gitrepo.Env{
				Base:       env,
				Cred:       users.Cred(),
				MirrorBase: mirrorEnv,
				AskPass:    askPass,
				Token:      cfg.GitHubToken,
				UserName:   cfg.GitUserName,
				UserEmail:  cfg.GitUserEmail,
			},
			BaseEnv:            env,
			BuildCred:          users.Cred(),
			PrepareDir:         users.PrepareDir,
			CompileTimeout:     cfg.CompileTimeout,
			NodeInstallTimeout: cfg.NodeInstallTimeout,
			StepTimeout:        cfg.StepTimeout,
			HTTP:               &http.Client{Timeout: 30 * time.Second},
			GitHubToken:        cfg.GitHubToken,
			CDNStore:           cdnStore,
			PerServerRsc:       cfg.PerServerRsc,
			RscPolicy: build.RscPolicy{
				AutoRotate:    cfg.RscAutoRotate,
				RotateBytes:   cfg.RscRotateBytes,
				RotatePercent: cfg.RscRotatePercent,
				MinVersion:    cfg.RscMinVersion,
			},
		}, em)
		return p.Run(ctx)
	}
	mgr = manager.New(cfg.DataDir, cfg.MaxConcurrent, cfg.KeepBuilds, exec, logger)
	if err := mgr.Load(); err != nil {
		return err
	}

	srv := &api.Server{
		Token:     cfg.APIToken,
		Version:   version,
		Manager:   mgr,
		Runtimes:  runtimes,
		Logger:    logger,
		CDNUpload: cfg.R2.Enabled(),
	}
	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.ListenAddr, "version", version)
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}

	logger.Info("draining builds and downloads", "timeout", cfg.DrainTimeout)
	drainCtx, stopDrain := context.WithTimeout(context.Background(), cfg.DrainTimeout)
	if err := srv.Drain(drainCtx); err != nil {
		logger.Warn("drain timeout reached, cancelling remaining builds", "err", err)
	}
	stopDrain()

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Stop builds first so open event streams receive their final result.
	if err := mgr.Shutdown(shutdownCtx); err != nil {
		logger.Warn("builds did not stop in time", "err", err)
	}
	return httpServer.Shutdown(shutdownCtx)
}

// pythonVersion returns the system python3's "major.minor", or "unknown".
func pythonVersion() string {
	out, err := osexec.Command("python3", "-c", "import sys; print('%d.%d' % sys.version_info[:2])").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// prepareServer sets up a server's directories: the server dir and its
// builds (artifacts, event logs) belong to the builder; the workspaces belong
// to the build user.
func prepareServer(users sandbox.Users, serverDir, bootstrapCache string) error {
	if err := users.BuilderDir(serverDir, 0o755); err != nil {
		return err
	}
	if err := users.BuilderDir(filepath.Join(serverDir, "builds"), 0o750); err != nil {
		return err
	}
	for _, d := range []string{"repo", "build", "buildcdn", "bootstrap-cache"} {
		if err := users.PrepareDir(filepath.Join(serverDir, d)); err != nil {
			return err
		}
	}
	return users.PrepareDir(bootstrapCache)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
