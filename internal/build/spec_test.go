package build

import (
	"strings"
	"testing"
	"time"
)

func validSpec() *Spec {
	return &Spec{
		BuildID:      1234,
		ServerID:     "main1",
		Repo:         "goonstation/goonstation",
		Branch:       "master",
		Byond:        Byond{Major: 516, Minor: 1667},
		RustgVersion: "3.4.0",
		MapID:        "COGMAP2",
		CDN: CDN{
			Version:       1,
			BaseURL:       "https://cdn-main1.goonhub.com",
			PreloadRscURL: "http://cdn-main1.goonhub.com/rsc.zip",
		},
		TestMerges: []TestMerge{{PRID: 123, Commit: "0123456789abcdef0123456789abcdef01234567"}, {PRID: 456}},
		Config:     Config{Secrets: "KEY value"},
		BuildEnv:   map[string]string{"DISCORD_BOT_URL": "https://bot.example"},
	}
}

func TestSpecValidateAcceptsValidSpec(t *testing.T) {
	if err := validSpec().Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}

func TestSpecValidateAcceptsUpload(t *testing.T) {
	s := validSpec()
	s.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: "rsc/main1/1234.zip"}
	if err := s.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}

func TestSpecValidateRejectsUnsafeValues(t *testing.T) {
	cases := map[string]func(*Spec){
		"buildId":          func(s *Spec) { s.BuildID = 0 },
		"serverId path":    func(s *Spec) { s.ServerID = "../etc" },
		"repo":             func(s *Spec) { s.Repo = "goonstation" },
		"repo dots":        func(s *Spec) { s.Repo = "../goonstation" },
		"branch option":    func(s *Spec) { s.Branch = "--upload-pack=x" },
		"branch dots":      func(s *Spec) { s.Branch = "a..b" },
		"byond":            func(s *Spec) { s.Byond.Minor = 0 },
		"rustg path":       func(s *Spec) { s.RustgVersion = "../x" },
		"mapId define":     func(s *Spec) { s.MapID = "X\n#define Y" },
		"map switch map":   func(s *Spec) { s.MapSwitch, s.MapID = true, "" },
		"cdn base":         func(s *Spec) { s.CDN.BaseURL = "javascript:alert(1)" },
		"cdn preload":      func(s *Spec) { s.CDN.PreloadRscURL = `http://x/"` },
		"timezone":         func(s *Spec) { s.Timezone = "Mars/Olympus" },
		"testmerge pr":     func(s *Spec) { s.TestMerges[0].PRID = -1 },
		"testmerge dup":    func(s *Spec) { s.TestMerges[1].PRID = 123 },
		"testmerge commit": func(s *Spec) { s.TestMerges[0].Commit = "HEAD" },
		"env key":          func(s *Spec) { s.BuildEnv["bad key"] = "x" },
		"env reserved":     func(s *Spec) { s.BuildEnv["BUILDSTAMP"] = "1" },
		"env newline":      func(s *Spec) { s.BuildEnv["X"] = "a\nB=c" },
		"upload prefix": func(s *Spec) {
			s.CDN.Upload = &CDNUpload{AssetsPrefix: "main2/", RscKey: "rsc/main1/1234.zip"}
		},
		"upload rsc key": func(s *Spec) {
			s.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: "rsc/main1/1.zip"}
		},
		"upload rsc key traversal": func(s *Spec) {
			s.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: "../rsc/main1/1234.zip"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := validSpec()
			mutate(s)
			if err := s.Validate(); err == nil {
				t.Fatal("Validate() = nil, want error")
			}
		})
	}
}

func TestGenerateDefines(t *testing.T) {
	s := validSpec()
	s.RPMode = true
	s.Timezone = "America/Toronto"
	now := time.Date(2026, 12, 1, 20, 5, 9, 0, time.UTC) // 15:05:09 EST

	got := GenerateDefines(s, DefinesInput{
		LocalHash:    "aaa",
		LocalAuthor:  `Wire "the" [dev]`,
		OriginHash:   "bbb",
		OriginAuthor: "Someone",
		MergedPRs:    []int{123, 456},
		Now:          now,
	})

	want := strings.Join([]string{
		"#define LIVE_SERVER",
		`var/global/vcs_revision = "aaa"`,
		`var/global/vcs_author = "Wire \"the\" \[dev]"`,
		`#define VCS_REVISION "aaa"`,
		`#define VCS_AUTHOR "Wire \"the\" \[dev]"`,
		`#define ORIGIN_REVISION "bbb"`,
		`#define ORIGIN_AUTHOR "Someone"`,
		`#define BUILD_TIME_TIMEZONE_ALPHA "America/Toronto"`,
		"#define BUILD_TIME_TIMEZONE_OFFSET -18000",
		`#define BUILD_TIME_FULL "2026-12-01 15:05:09"`,
		"#define BUILD_TIME_YEAR 2026",
		"#define BUILD_TIME_MONTH 12",
		"#define BUILD_TIME_DAY 1",
		"#define BUILD_TIME_HOUR 15",
		"#define BUILD_TIME_MINUTE 5",
		"#define BUILD_TIME_SECOND 9",
		"#define BUILD_TIME_UNIX 1796155509",
		`#define PRELOAD_RSC_URL "http://cdn-main1.goonhub.com/rsc.zip"`,
		`#define CDN_URL "https://cdn-main1.goonhub.com"`,
		"#define CDN_VERSION 1",
		"#define MAP_OVERRIDE_COGMAP2",
		"#define RP_MODE",
		"#define TESTMERGE_PRS list(123,456)",
		"#define TESTMERGE_123",
		"#define TESTMERGE_456",
	}, "\n")

	if got != want {
		t.Fatalf("GenerateDefines() mismatch\n got:\n%s\nwant:\n%s", got, want)
	}
}

func TestGenerateDefinesDefaultsToUTCWithoutExtras(t *testing.T) {
	s := validSpec()
	s.MapID = ""
	got := GenerateDefines(s, DefinesInput{Now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
	for _, want := range []string{`BUILD_TIME_TIMEZONE_ALPHA "UTC"`, "BUILD_TIME_TIMEZONE_OFFSET 0"} {
		if !strings.Contains(got, want) {
			t.Errorf("defines missing %q", want)
		}
	}
	for _, unwanted := range []string{"MAP_OVERRIDE", "RP_MODE", "TESTMERGE"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("defines unexpectedly contain %q", unwanted)
		}
	}
}

func TestGenerateBuildEnv(t *testing.T) {
	s := validSpec()
	s.BuildEnv["DISCORD_BOT_CRASH_KEY"] = "k"
	want := "BUILDSTAMP=1234\nBYOND_MAJOR_VERSION=516\nBYOND_MINOR_VERSION=1667\nRUSTG_VERSION=3.4.0\n" +
		"DISCORD_BOT_CRASH_KEY=k\nDISCORD_BOT_URL=https://bot.example"
	if got := GenerateBuildEnv(s); got != want {
		t.Fatalf("GenerateBuildEnv() = %q, want %q", got, want)
	}
}
