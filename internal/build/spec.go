// Package build implements the game build pipeline, a port of the execution
// half of goonhub's App\Libraries\GameBuilder\Build.
package build

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Spec is the build request goonhub sends to POST /v1/builds.
type Spec struct {
	// BuildID is goonhub's GameBuild id. It is also the build stamp and the
	// builder's build id.
	BuildID      int64       `json:"buildId"`
	ServerID     string      `json:"serverId"`
	MapSwitch    bool        `json:"mapSwitch"`
	Repo         string      `json:"repo"`
	Branch       string      `json:"branch"`
	Byond        Byond       `json:"byond"`
	RustgVersion string      `json:"rustgVersion"`
	MapID        string      `json:"mapId,omitempty"`
	RPMode       bool        `json:"rpMode"`
	CDN          CDN         `json:"cdn"`
	Timezone     string      `json:"timezone,omitempty"`
	TestMerges   []TestMerge `json:"testMerges"`
	Config       Config      `json:"config"`
	// BuildEnv holds extra .env.build entries (e.g. DISCORD_BOT_URL).
	BuildEnv map[string]string `json:"buildEnv,omitempty"`
}

// Byond is the BYOND version to compile with.
type Byond struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
}

// Version returns "major.minor".
func (b Byond) Version() string { return fmt.Sprintf("%d.%d", b.Major, b.Minor) }

// CDN settings for the browserassets build and build defines.
type CDN struct {
	Version int `json:"version"`
	// BaseURL is passed to the browserassets build as CDN_BASE_URL.
	BaseURL string `json:"baseUrl"`
	// PreloadRscURL is written to the PRELOAD_RSC_URL define.
	PreloadRscURL string `json:"preloadRscUrl"`
	// BackgroundRscURLs are written to the BACKGROUND_RSC_URLS define.
	BackgroundRscURLs []string `json:"-"`
	// Upload, when set, makes the builder upload the CDN assets and rsc.zip
	// to object storage itself instead of returning cdn.tar.gz.
	Upload *CDNUpload `json:"upload,omitempty"`
}

// CDNUpload names where this build's CDN files go in the bucket. The keys
// are fixed by the server and build ids; they are spelled out so goonhub
// and the builder agree on them explicitly.
type CDNUpload struct {
	// AssetsPrefix must be "<serverId>/".
	AssetsPrefix string `json:"assetsPrefix"`
	// RscKey must be "rsc/<serverId>/<buildId>.zip".
	RscKey string `json:"rscKey"`
}

// TestMerge is a pull request to merge into the build.
type TestMerge struct {
	PRID int `json:"prId"`
	// Commit pins the PR to a commit. When empty, the PR head is used and
	// reported back in a testmerge event so goonhub can pin it.
	Commit string `json:"commit,omitempty"`
}

// Config carries runtime secrets. They are written into the build only at
// the packaging step.
type Config struct {
	// Secrets is appended to config/config.txt, one "KEY value" per line.
	Secrets string `json:"secrets"`
}

var (
	serverIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	branchRe   = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	versionRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	mapIDRe    = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	commitRe   = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	envKeyRe   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
)

// reservedEnv are .env.build keys the builder writes itself.
var reservedEnv = map[string]bool{
	"BUILDSTAMP":          true,
	"BYOND_MAJOR_VERSION": true,
	"BYOND_MINOR_VERSION": true,
	"RUSTG_VERSION":       true,
}

// Validate checks every field that ends up in paths, URLs, git arguments,
// DM defines or generated files.
func (s *Spec) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if s.BuildID <= 0 {
		add("buildId must be positive")
	}
	if !serverIDRe.MatchString(s.ServerID) {
		add("serverId is invalid")
	}
	if !repoRe.MatchString(s.Repo) || strings.Contains(s.Repo, "..") {
		add("repo must be owner/name")
	}
	if !branchRe.MatchString(s.Branch) || strings.HasPrefix(s.Branch, "-") ||
		strings.Contains(s.Branch, "..") || strings.HasSuffix(s.Branch, "/") || strings.HasSuffix(s.Branch, ".lock") {
		add("branch is invalid")
	}
	if s.Byond.Major <= 0 || s.Byond.Minor <= 0 {
		add("byond major and minor must be positive")
	}
	if !versionRe.MatchString(s.RustgVersion) || strings.HasPrefix(s.RustgVersion, ".") {
		add("rustgVersion is invalid")
	}
	if s.MapID != "" && !mapIDRe.MatchString(s.MapID) {
		add("mapId is invalid")
	}
	if s.MapSwitch && s.MapID == "" {
		add("mapId is required for map switches")
	}
	if s.CDN.Version < 0 {
		add("cdn.version must not be negative")
	}
	if err := checkURL(s.CDN.BaseURL); err != nil {
		add("cdn.baseUrl: %v", err)
	}
	if err := checkURL(s.CDN.PreloadRscURL); err != nil {
		add("cdn.preloadRscUrl: %v", err)
	}
	if u := s.CDN.Upload; u != nil {
		if u.AssetsPrefix != s.ServerID+"/" {
			add("cdn.upload.assetsPrefix must be %q", s.ServerID+"/")
		}
		if want := fmt.Sprintf("rsc/%s/%d.zip", s.ServerID, s.BuildID); u.RscKey != want {
			add("cdn.upload.rscKey must be %q", want)
		}
	}
	if s.Timezone != "" {
		if _, err := time.LoadLocation(s.Timezone); err != nil {
			add("timezone is invalid")
		}
	}
	seen := map[int]bool{}
	for i, tm := range s.TestMerges {
		if tm.PRID <= 0 {
			add("testMerges[%d].prId must be positive", i)
		}
		if seen[tm.PRID] {
			add("testMerges[%d].prId is duplicated", i)
		}
		seen[tm.PRID] = true
		if tm.Commit != "" && !commitRe.MatchString(tm.Commit) {
			add("testMerges[%d].commit must be a lowercase hex commit hash", i)
		}
	}
	if strings.ContainsRune(s.Config.Secrets, 0) {
		add("config.secrets must not contain NUL bytes")
	}
	for k, v := range s.BuildEnv {
		if !envKeyRe.MatchString(k) {
			add("buildEnv key %q is invalid", k)
		}
		if reservedEnv[k] {
			add("buildEnv key %q is reserved", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			add("buildEnv value for %q must be a single line", k)
		}
	}

	return errors.Join(errs...)
}

func checkURL(raw string) error {
	if raw == "" {
		return errors.New("required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http(s) URL")
	}
	if strings.ContainsAny(raw, "\"\\\r\n ") {
		return errors.New("contains invalid characters")
	}
	return nil
}
