package build

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"goonstation-builder/internal/gitrepo"
)

type recordedMerge struct {
	prID      int
	commit    string
	merged    bool
	conflicts string
}

type fakeEmitter struct {
	mu      sync.Mutex
	logs    []string
	commits []string
	merges  []recordedMerge
}

func (f *fakeEmitter) Log(line, group string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, group+"|"+line)
}
func (f *fakeEmitter) Output(stream, line string) {}
func (f *fakeEmitter) Commit(hash string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commits = append(f.commits, hash)
}
func (f *fakeEmitter) TestMerge(prID int, commit string, merged bool, conflicts string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.merges = append(f.merges, recordedMerge{prID, commit, merged, conflicts})
}

// upstream is a local stand-in for the GitHub repo, with pull request refs.
type upstream struct {
	t    *testing.T
	dir  string
	env  []string
	pr1  string // head of PR 1 (clean merge)
	pr2  string // head of PR 2 (conflicts with master)
	base string // remote base for gitrepo.Env.RemoteBase
}

func (u *upstream) git(args ...string) string {
	u.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = u.dir
	cmd.Env = u.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		u.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (u *upstream) write(path, content string, mode os.FileMode) {
	u.t.Helper()
	full := filepath.Join(u.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		u.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		u.t.Fatal(err)
	}
}

func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

func newUpstream(t *testing.T, home string) *upstream {
	t.Helper()
	base := filepath.Join(t.TempDir(), "remotes")
	u := &upstream{
		t:    t,
		dir:  filepath.Join(base, "goonstation", "goonstation"),
		base: base,
		env: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + home,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com",
			"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com",
		},
	}
	if err := os.MkdirAll(u.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	u.git("init", "-q", "-b", "master")
	u.write("tools/bootstrap/python", "#!/bin/sh\nexit 0\n", 0o755)
	u.write("_std/setup.dm", "// std\n", 0o644)
	u.write("config/config.txt", "SERVER_NAME test\n", 0o644)
	u.write("strings/a.txt", "base\n", 0o644)
	u.git("add", "-A")
	u.git("commit", "-q", "-m", "initial")

	// PR 1 adds a file: merges cleanly.
	u.git("checkout", "-q", "-b", "feature1")
	u.write("strings/pr1.txt", "pr1\n", 0o644)
	u.git("add", "-A")
	u.git("commit", "-q", "-m", "pr1")
	u.pr1 = u.git("rev-parse", "HEAD")
	u.git("update-ref", "refs/pull/1/head", u.pr1)

	// PR 2 edits a.txt, which master also edits: conflicts.
	u.git("checkout", "-q", "master")
	u.git("checkout", "-q", "-b", "feature2")
	u.write("strings/a.txt", "pr2\n", 0o644)
	u.git("commit", "-q", "-am", "pr2")
	u.pr2 = u.git("rev-parse", "HEAD")
	u.git("update-ref", "refs/pull/2/head", u.pr2)

	u.git("checkout", "-q", "master")
	u.write("strings/a.txt", "master change\n", 0o644)
	u.git("commit", "-q", "-am", "master change")
	return u
}

func TestPipelineTestMergesAndPackaging(t *testing.T) {
	requireTools(t, "git", "rsync", "tar")
	home := t.TempDir()
	up := newUpstream(t, home)
	data := t.TempDir()

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/goonstation/goonstation/pulls/1" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"number":1}`)
	}))
	defer gh.Close()

	spec := validSpec()
	spec.TestMerges = []TestMerge{{PRID: 1}, {PRID: 2}}
	spec.Config.Secrets = "SECRET_KEY hunter2"

	baseEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1"}
	paths := Paths{
		RepoDir:   filepath.Join(data, "servers", "main1", "repo"),
		BuildDir:  filepath.Join(data, "servers", "main1", "build"),
		CdnDir:    filepath.Join(data, "servers", "main1", "buildcdn"),
		SharedGit: filepath.Join(data, "shared-git"),
		OutDir:    filepath.Join(data, "servers", "main1", "builds", "1234"),
	}
	em := &fakeEmitter{}
	p := NewPipeline(spec, paths, Deps{
		GitEnv: gitrepo.Env{
			Base: baseEnv, UserName: "robuddybot", UserEmail: "robuddybot@goonhub.com",
			RemoteBase: up.base,
		},
		BaseEnv:      baseEnv,
		StepTimeout:  time.Minute,
		GitHubAPIURL: gh.URL,
		Now:          func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) },
	}, em)

	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(p.repo.Init(ctx))
	must(p.repo.CheckoutRemote(ctx, "master"))
	must(p.repo.Setup(ctx, "master"))
	must(p.repo.Fetch(ctx))
	must(p.repo.Reset(ctx))
	must(p.reportCommit(ctx))
	must(p.mergeTestMerges(ctx))

	master := up.git("rev-parse", "master")
	if len(em.commits) != 1 || em.commits[0] != master {
		t.Fatalf("commits = %v, want [%s]", em.commits, master)
	}
	want := []recordedMerge{
		{1, up.pr1, true, ""},
		{2, up.pr2, false, "strings/a.txt"},
	}
	if len(em.merges) != 2 || em.merges[0] != want[0] || em.merges[1] != want[1] {
		t.Fatalf("merges = %+v, want %+v", em.merges, want)
	}
	if len(p.testMergeSuccesses) != 1 || p.testMergeSuccesses[0] != 1 {
		t.Fatalf("successes = %v", p.testMergeSuccesses)
	}

	// The token must never be stored in the checkout's git config.
	cfg, _ := os.ReadFile(filepath.Join(paths.RepoDir, ".git", "config"))
	if strings.Contains(string(cfg), "x-access-token") {
		t.Fatal("credentials written to .git/config")
	}

	must(p.prepareBuildDir(ctx))
	defines, _ := os.ReadFile(filepath.Join(paths.BuildDir, "_std", "__build.dm"))
	for _, want := range []string{"#define TESTMERGE_PRS list(1)", `#define ORIGIN_REVISION "` + master + `"`} {
		if !strings.Contains(string(defines), want) {
			t.Errorf("defines missing %q:\n%s", want, defines)
		}
	}
	if _, err := os.Stat(filepath.Join(paths.BuildDir, ".git")); err == nil {
		t.Error("build dir contains .git")
	}
	cfgTxt, _ := os.ReadFile(filepath.Join(paths.BuildDir, "config", "config.txt"))
	if strings.Contains(string(cfgTxt), "hunter2") {
		t.Fatal("secrets written before packaging")
	}

	// Stand-ins for compiler output.
	must(os.WriteFile(filepath.Join(paths.BuildDir, "goonstation.dmb"), []byte("dmb"), 0o644))
	must(os.WriteFile(filepath.Join(paths.BuildDir, "goonstation.rsc"), []byte("rsc"), 0o644))

	must(p.createGameArtifacts(ctx))

	files := readTarGz(t, filepath.Join(paths.OutDir, ArtifactGame))
	if !strings.Contains(files["config/config.txt"], "SERVER_NAME test\nSECRET_KEY hunter2") {
		t.Errorf("config.txt in archive = %q", files["config/config.txt"])
	}
	if !strings.HasPrefix(files[".env.build"], "BUILDSTAMP=1234\n") {
		t.Errorf(".env.build in archive = %q", files[".env.build"])
	}
	if files["testmerges/1.json"] != `{"number":1}` {
		t.Errorf("testmerges/1.json = %q", files["testmerges/1.json"])
	}
	if files["goonstation.dmb"] != "dmb" {
		t.Error("archive missing goonstation.dmb")
	}
	if _, ok := files["_std/setup.dm"]; ok {
		t.Error("archive includes files outside the include list")
	}

	for _, leaked := range []string{".env.build", "config/config.txt"} {
		if _, err := os.Stat(filepath.Join(paths.BuildDir, leaked)); err == nil {
			t.Errorf("%s left in build dir after packaging", leaked)
		}
	}

	zr, err := zip.OpenReader(filepath.Join(paths.OutDir, ArtifactRsc))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if len(zr.File) != 1 || zr.File[0].Name != "goonstation.rsc" {
		t.Fatalf("rsc.zip entries = %v", zr.File)
	}

	arts, err := p.artifacts()
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 2 || arts[0].Name != ArtifactGame || len(arts[0].SHA256) != 64 {
		t.Fatalf("artifacts = %+v", arts)
	}
}

func TestPinnedTestMergeUsesCommit(t *testing.T) {
	requireTools(t, "git")
	home := t.TempDir()
	up := newUpstream(t, home)
	pinned := up.pr1

	// Move PR 1 on: the build must still use the pinned commit.
	up.git("checkout", "-q", "feature1")
	up.write("strings/pr1.txt", "newer\n", 0o644)
	up.git("commit", "-q", "-am", "pr1 update")
	up.git("update-ref", "refs/pull/1/head", up.git("rev-parse", "HEAD"))
	up.git("checkout", "-q", "master")

	data := t.TempDir()
	spec := validSpec()
	spec.TestMerges = []TestMerge{{PRID: 1, Commit: pinned}}
	baseEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1"}
	em := &fakeEmitter{}
	p := NewPipeline(spec, Paths{
		RepoDir:   filepath.Join(data, "repo"),
		SharedGit: filepath.Join(data, "shared-git"),
	}, Deps{
		GitEnv:      gitrepo.Env{Base: baseEnv, UserName: "robuddybot", UserEmail: "r@example.com", RemoteBase: up.base},
		BaseEnv:     baseEnv,
		StepTimeout: time.Minute,
	}, em)

	ctx := context.Background()
	for _, step := range []func(context.Context) error{
		p.repo.Init,
		func(ctx context.Context) error { return p.repo.CheckoutRemote(ctx, "master") },
		p.mergeTestMerges,
	} {
		if err := step(ctx); err != nil {
			t.Fatal(err)
		}
	}

	if len(em.merges) != 1 || em.merges[0].commit != pinned || !em.merges[0].merged {
		t.Fatalf("merges = %+v", em.merges)
	}
	content, _ := os.ReadFile(filepath.Join(p.paths.RepoDir, "strings", "pr1.txt"))
	if string(content) != "pr1\n" {
		t.Fatalf("pr1.txt = %q, want pinned content", content)
	}
}

func readTarGz(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			files[strings.TrimPrefix(h.Name, "./")] = string(b)
		}
	}
}
