// Package config loads the builder's configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Config holds all runtime settings for the builder.
type Config struct {
	// ListenAddr is the address the HTTP API listens on.
	ListenAddr string
	// APIToken authenticates goonhub's requests (Authorization: Bearer <token>).
	APIToken string
	// DataDir is the persistent volume holding repos, caches, runtimes and build outputs.
	DataDir string
	// GitHubToken is a read-only token used for cloning/fetching (including +secret).
	// It is only ever passed to git network operations, never to build steps.
	GitHubToken string
	// MaxConcurrent is the maximum number of builds that run at once.
	MaxConcurrent int
	// KeepBuilds is how many finished builds (and their artifacts) are kept per server.
	KeepBuilds int
	// DrainTimeout bounds the wait for accepted builds and downloads on shutdown.
	DrainTimeout time.Duration
	// CompileTimeout bounds the DreamMaker step.
	CompileTimeout time.Duration
	// NodeInstallTimeout bounds `npm install` for browserassets.
	NodeInstallTimeout time.Duration
	// StepTimeout bounds every other command that has no specific timeout.
	StepTimeout time.Duration
	// ByondBaseURL serves BYOND zips at {base}/{major}/{major}.{minor}_byond_linux.zip.
	ByondBaseURL string
	// RustgBaseURL serves rust-g zips at {base}/{version}.zip.
	RustgBaseURL string
	// TracyWriterURL is the byond-tracy-writer latest.zip URL.
	TracyWriterURL string
	// GitUserName / GitUserEmail are used for test merge commits.
	GitUserName  string
	GitUserEmail string
	// Isolate runs build commands as BuildUID/BuildGID, separate from the
	// builder, so repo-controlled code can't read the builder's tokens or
	// build secrets. Disable only for local development.
	Isolate  bool
	BuildUID int
	BuildGID int
	// R2 is the S3-compatible bucket CDN files are uploaded to. Optional:
	// without it, builds that ask for an upload are rejected.
	R2               R2Config
	PerServerRsc     bool
	RscAutoRotate    bool
	RscRotateBytes   int
	RscRotatePercent int
	RscMinVersion    int
}

// R2Config is an S3-compatible bucket (Cloudflare R2, or MinIO in development).
type R2Config struct {
	Endpoint        string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	// Region is "auto" for R2.
	Region string
}

// Enabled reports whether a bucket is configured.
func (r R2Config) Enabled() bool { return r.Endpoint != "" }

// Load reads configuration from the environment.
func Load() (*Config, error) {
	c := &Config{
		ListenAddr:     env("BUILDER_LISTEN_ADDR", ":8080"),
		APIToken:       os.Getenv("BUILDER_API_TOKEN"),
		DataDir:        env("BUILDER_DATA_DIR", "/data"),
		GitHubToken:    os.Getenv("BUILDER_GITHUB_TOKEN"),
		ByondBaseURL:   env("BUILDER_BYOND_BASE_URL", "https://byond-builds.dm-lang.org"),
		RustgBaseURL:   env("BUILDER_RUSTG_BASE_URL", "https://rustg.goonhub.com"),
		TracyWriterURL: env("BUILDER_TRACY_WRITER_URL", "https://byond-tracy-writer.goonhub.com/latest.zip"),
		GitUserName:    env("BUILDER_GIT_USER_NAME", "robuddybot"),
		GitUserEmail:   env("BUILDER_GIT_USER_EMAIL", "robuddybot@goonhub.com"),
		R2: R2Config{
			Endpoint:        os.Getenv("BUILDER_R2_ENDPOINT"),
			Bucket:          os.Getenv("BUILDER_R2_BUCKET"),
			AccessKeyID:     os.Getenv("BUILDER_R2_ACCESS_KEY_ID"),
			SecretAccessKey: os.Getenv("BUILDER_R2_SECRET_ACCESS_KEY"),
			Region:          env("BUILDER_R2_REGION", "auto"),
		},
	}

	var err error
	if c.MaxConcurrent, err = envInt("BUILDER_MAX_CONCURRENT", 2); err != nil {
		return nil, err
	}
	if c.KeepBuilds, err = envInt("BUILDER_KEEP_BUILDS", 3); err != nil {
		return nil, err
	}
	if c.DrainTimeout, err = envDuration("BUILDER_DRAIN_TIMEOUT", 2*time.Minute); err != nil {
		return nil, err
	}
	if c.CompileTimeout, err = envDuration("BUILDER_COMPILE_TIMEOUT", 300*time.Second); err != nil {
		return nil, err
	}
	if c.NodeInstallTimeout, err = envDuration("BUILDER_NODE_INSTALL_TIMEOUT", 300*time.Second); err != nil {
		return nil, err
	}
	if c.StepTimeout, err = envDuration("BUILDER_STEP_TIMEOUT", 300*time.Second); err != nil {
		return nil, err
	}
	if c.BuildUID, err = envInt("BUILDER_BUILD_UID", 1000); err != nil {
		return nil, err
	}
	if c.BuildGID, err = envInt("BUILDER_BUILD_GID", 1000); err != nil {
		return nil, err
	}
	if c.Isolate, err = envBool("BUILDER_ISOLATE", true); err != nil {
		return nil, err
	}
	if c.PerServerRsc, err = envBool("BUILDER_PER_SERVER_RSC", true); err != nil {
		return nil, err
	}

	if c.RscAutoRotate, err = envBool("BUILDER_RSC_AUTO_ROTATE", c.PerServerRsc); err != nil {
		return nil, err
	}
	if c.RscRotateBytes, err = envInt("BUILDER_RSC_ROTATE_BYTES", 20<<20); err != nil {
		return nil, err
	}
	if c.RscRotatePercent, err = envInt("BUILDER_RSC_ROTATE_PERCENT", 10); err != nil {
		return nil, err
	}
	if c.RscMinVersion, err = envInt("BUILDER_RSC_MIN_VERSION", 1); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve BUILDER_DATA_DIR: %w", err)
	}
	c.DataDir = abs

	return c, nil
}

// Validate checks that required settings are present and sane.
func (c *Config) Validate() error {
	if len(c.APIToken) < 32 {
		return errors.New("BUILDER_API_TOKEN must be set to at least 32 characters")
	}
	if c.MaxConcurrent < 1 {
		return errors.New("BUILDER_MAX_CONCURRENT must be at least 1")
	}
	if c.KeepBuilds < 1 {
		return errors.New("BUILDER_KEEP_BUILDS must be at least 1")
	}
	if c.DataDir == "" {
		return errors.New("BUILDER_DATA_DIR must be set")
	}
	if c.Isolate && (c.BuildUID <= 0 || c.BuildGID <= 0) {
		return errors.New("BUILDER_BUILD_UID and BUILDER_BUILD_GID must be positive")
	}
	if c.RscAutoRotate && !c.PerServerRsc {
		return errors.New("BUILDER_RSC_AUTO_ROTATE requires BUILDER_PER_SERVER_RSC")
	}
	if c.RscRotateBytes < 1 {
		return errors.New("BUILDER_RSC_ROTATE_BYTES must be positive")
	}
	if c.RscRotatePercent < 1 || c.RscRotatePercent > 100 {
		return errors.New("BUILDER_RSC_ROTATE_PERCENT must be between 1 and 100")
	}
	if c.RscMinVersion < 1 {
		return errors.New("BUILDER_RSC_MIN_VERSION must be positive")
	}
	r := c.R2
	if r.Endpoint != "" || r.Bucket != "" || r.AccessKeyID != "" || r.SecretAccessKey != "" {
		if r.Endpoint == "" || r.Bucket == "" || r.AccessKeyID == "" || r.SecretAccessKey == "" {
			return errors.New("BUILDER_R2_ENDPOINT, BUILDER_R2_BUCKET, BUILDER_R2_ACCESS_KEY_ID and BUILDER_R2_SECRET_ACCESS_KEY must be set together")
		}
		u, err := url.Parse(r.Endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
			return errors.New("BUILDER_R2_ENDPOINT must be an http(s) URL with no path, e.g. https://<account>.r2.cloudflarestorage.com")
		}
	}
	return nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func envDuration(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return d, nil
}

func envBool(key string, def bool) (bool, error) {
	switch v := env(key, strconv.FormatBool(def)); v {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true or false, got %q", key, v)
	}
}
