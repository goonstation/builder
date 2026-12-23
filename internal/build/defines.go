package build

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefinesInput holds the values that depend on the checkout.
type DefinesInput struct {
	LocalHash    string
	LocalAuthor  string
	OriginHash   string
	OriginAuthor string
	// MergedPRs are the test merges that merged cleanly, in merge order.
	MergedPRs []int
	Now       time.Time
}

// dmString escapes s for use inside a DM string literal.
func dmString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", " ", "\r", " ", "[", `\[`)
	return `"` + r.Replace(s) + `"`
}

// GenerateDefines renders _std/__build.dm, matching the PHP
// Build::generateBuildDefines().
func GenerateDefines(s *Spec, in DefinesInput) string {
	loc := time.UTC
	if s.Timezone != "" {
		if l, err := time.LoadLocation(s.Timezone); err == nil {
			loc = l
		}
	}
	now := in.Now.In(loc)
	_, offset := now.Zone()

	d := []string{
		"#define LIVE_SERVER",
		"var/global/vcs_revision = " + dmString(in.LocalHash),
		"var/global/vcs_author = " + dmString(in.LocalAuthor),
		"#define VCS_REVISION " + dmString(in.LocalHash),
		"#define VCS_AUTHOR " + dmString(in.LocalAuthor),
		"#define ORIGIN_REVISION " + dmString(in.OriginHash),
		"#define ORIGIN_AUTHOR " + dmString(in.OriginAuthor),
		"#define BUILD_TIME_TIMEZONE_ALPHA " + dmString(loc.String()),
		"#define BUILD_TIME_TIMEZONE_OFFSET " + strconv.Itoa(offset),
		"#define BUILD_TIME_FULL " + dmString(now.Format("2006-01-02 15:04:05")),
		"#define BUILD_TIME_YEAR " + strconv.Itoa(now.Year()),
		"#define BUILD_TIME_MONTH " + strconv.Itoa(int(now.Month())),
		"#define BUILD_TIME_DAY " + strconv.Itoa(now.Day()),
		"#define BUILD_TIME_HOUR " + strconv.Itoa(now.Hour()),
		"#define BUILD_TIME_MINUTE " + strconv.Itoa(now.Minute()),
		"#define BUILD_TIME_SECOND " + strconv.Itoa(now.Second()),
		"#define BUILD_TIME_UNIX " + strconv.FormatInt(now.Unix(), 10),
		"#define PRELOAD_RSC_URL " + dmString(s.CDN.PreloadRscURL),
		// The game's default for config.cdn, the runtime base of asset URLs.
		// Same value as the browserassets build's CDN_BASE_URL.
		"#define CDN_URL " + dmString(strings.TrimRight(s.CDN.BaseURL, "/")),
		"#define CDN_VERSION " + strconv.Itoa(s.CDN.Version),
	}

	if urls := s.CDN.BackgroundRscURLs; len(urls) > 0 {
		quoted := make([]string, len(urls))
		for i, u := range urls {
			quoted[i] = dmString(u)
		}
		d = append(d, "#define BACKGROUND_RSC_URLS list("+strings.Join(quoted, ", ")+")")
	}
	if s.MapID != "" {
		d = append(d, "#define MAP_OVERRIDE_"+s.MapID)
	}
	if s.RPMode {
		d = append(d, "#define RP_MODE")
	}
	if len(in.MergedPRs) > 0 {
		ids := make([]string, len(in.MergedPRs))
		for i, id := range in.MergedPRs {
			ids[i] = strconv.Itoa(id)
		}
		d = append(d, fmt.Sprintf("#define TESTMERGE_PRS list(%s)", strings.Join(ids, ",")))
		for _, id := range in.MergedPRs {
			d = append(d, fmt.Sprintf("#define TESTMERGE_%d", id))
		}
	}

	return strings.Join(d, "\n")
}

// GenerateBuildEnv renders .env.build, matching the PHP builder's output.
func GenerateBuildEnv(s *Spec) string {
	lines := []string{
		"BUILDSTAMP=" + strconv.FormatInt(s.BuildID, 10),
		"BYOND_MAJOR_VERSION=" + strconv.Itoa(s.Byond.Major),
		"BYOND_MINOR_VERSION=" + strconv.Itoa(s.Byond.Minor),
		"RUSTG_VERSION=" + s.RustgVersion,
	}
	keys := make([]string, 0, len(s.BuildEnv))
	for k := range s.BuildEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		lines = append(lines, k+"="+s.BuildEnv[k])
	}
	return strings.Join(lines, "\n")
}
