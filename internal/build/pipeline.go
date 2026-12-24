package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"goonstation-builder/internal/events"
	"goonstation-builder/internal/gitrepo"
	"goonstation-builder/internal/runner"
)

// Artifact file names served by GET /v1/builds/{id}/artifacts/{name}.
const (
	ArtifactGame = "game.tar.gz"
	ArtifactRsc  = "rsc.zip"
	ArtifactCDN  = "cdn.tar.gz"
)

// gameInclude is what goes into the deployed game archive.
var gameInclude = []string{
	"goonstation.dmb", "goonstation.rsc", "buildByond.conf", ".env.build", "cdn-manifest.json",
	"libprof.so",
	"assets", "config", "strings", "sound", "tools", "testmerges",
	"+secret/assets", "+secret/strings", "+secret/icons",
	// Only the mapping file
	"+secret/tgui/secret-mapping.json",
}

// Emitter receives everything the pipeline reports.
type Emitter interface {
	// Log writes a builder message. group marks the start of a UI log group.
	Log(line, group string)
	// Output writes a line of command output.
	Output(stream, line string)
	// Commit reports the commit being built.
	Commit(hash string)
	// TestMerge reports a processed test merge.
	TestMerge(prID int, commit string, merged bool, conflicts string)
}

// Paths are the on-disk locations for one server's build.
type Paths struct {
	RepoDir   string // persistent checkout
	BuildDir  string // scratch copy that gets compiled
	CdnDir    string // persistent tgui/browserassets workspace (keeps node_modules)
	SharedGit string // shared bare references
	RscDir    string // persistent builder-owned state for this server
	OutDir    string // this build's artifacts
}

// Deps are shared services and settings.
type Deps struct {
	Runtimes *Runtimes
	GitEnv   gitrepo.Env
	// BaseEnv is the environment for build commands (build user).
	BaseEnv []string
	// BuildCred is the unprivileged user that runs every command which
	// touches repo-controlled code. Nil runs them as the builder (development
	// and tests). Packaging, which handles secrets, always runs as the builder.
	BuildCred *syscall.Credential
	// PrepareDir creates a directory (and missing parents) writable by the
	// build user. Defaults to os.MkdirAll.
	PrepareDir         func(path string) error
	CompileTimeout     time.Duration
	NodeInstallTimeout time.Duration
	StepTimeout        time.Duration
	HTTP               *http.Client
	GitHubToken        string
	GitHubAPIURL       string
	// CDNStore receives CDN uploads for specs with cdn.upload set. Nil when
	// object storage isn't configured.
	CDNStore     CDNStore
	PerServerRsc bool
	RscPolicy    RscPolicy
	Now          func() time.Time
}

// Pipeline runs one build.
type Pipeline struct {
	spec  *Spec
	paths Paths
	deps  Deps
	em    Emitter
	repo  *gitrepo.Repo
	rsc   []*rscPack // core first; empty without RSC tracking

	// cdnBuild is buildCdn; tests replace it.
	cdnBuild func(context.Context, Emitter) error

	repoReady          bool
	testMergeBranch    string
	testMergeSuccesses []int
}

// NewPipeline prepares a pipeline for spec.
func NewPipeline(spec *Spec, paths Paths, deps Deps, em Emitter) *Pipeline {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.GitHubAPIURL == "" {
		deps.GitHubAPIURL = "https://api.github.com"
	}
	if deps.HTTP == nil {
		deps.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if deps.PrepareDir == nil {
		deps.PrepareDir = func(p string) error { return os.MkdirAll(p, 0o750) }
	}
	if deps.GitEnv.PrepareDir == nil {
		deps.GitEnv.PrepareDir = deps.PrepareDir
	}
	p := &Pipeline{spec: spec, paths: paths, deps: deps, em: em}
	p.cdnBuild = p.buildCdn
	p.repo = gitrepo.New(paths.RepoDir, paths.SharedGit, spec.Repo, deps.GitEnv, em, deps.StepTimeout)
	return p
}

// Run executes the build and returns its result event (without seq).
func (p *Pipeline) Run(ctx context.Context) events.Event {
	err := p.run(ctx)
	res := events.Event{Type: events.TypeResult, Status: events.StatusSucceeded}

	switch {
	case err == nil:
		arts, aerr := p.artifacts()
		if aerr != nil {
			res.Status, res.Error = events.StatusFailed, aerr.Error()
		} else {
			res.Artifacts = arts
		}
	case errors.Is(err, context.Canceled):
		res.Status = events.StatusCancelled
	default:
		res.Status, res.Error = events.StatusFailed, errorMessage(err)
	}

	// Branch details feed goonhub's Discord notification, even on failure.
	if p.repoReady {
		infoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if hash, err := p.repo.Hash(infoCtx, p.spec.Branch); err == nil {
			res.BranchCommit = hash
			res.Author, _ = p.repo.Author(infoCtx, hash)
			res.Message, _ = p.repo.Message(infoCtx, hash)
		}
	}
	return res
}

// errorMessage mirrors the PHP builder: a failed command reports its stderr
// (or stdout), anything else its message.
func errorMessage(err error) string {
	var ce *runner.CommandError
	if errors.As(err, &ce) {
		if out := ce.Output(); out != "" {
			return out
		}
	}
	return err.Error()
}

func (p *Pipeline) run(ctx context.Context) error {
	p.em.Log("Starting build", "")
	if p.spec.MapSwitch {
		p.em.Log("Detected map switch", "")
	}

	p.em.Log("Resetting repo", "Repo")
	if err := p.repo.Init(ctx); err != nil {
		return err
	}
	if err := p.repo.CheckoutRemote(ctx, p.spec.Branch); err != nil {
		return err
	}
	p.repoReady = true
	if err := p.repo.Setup(ctx, p.spec.Branch); err != nil {
		return err
	}

	steps := p.fullBuild
	if p.spec.MapSwitch {
		steps = p.mapSwitchBuild
	}
	if err := steps(ctx); err != nil {
		return err
	}
	if err := p.createGameArtifacts(ctx); err != nil {
		return err
	}
	return p.uploadCdn(ctx)
}

func (p *Pipeline) fullBuild(ctx context.Context) error {
	if err := p.repo.Fetch(ctx); err != nil {
		return err
	}
	if err := p.repo.Reset(ctx); err != nil {
		return err
	}
	if err := p.reportCommit(ctx); err != nil {
		return err
	}
	if err := p.mergeTestMerges(ctx); err != nil {
		return err
	}
	if err := p.prepareRsc(ctx); err != nil {
		return fmt.Errorf("prepare RSC: %w", err)
	}
	// The CDN build only needs the checkout, and nothing the compiler reads
	// comes from it (the game loads cdn-manifest.json at runtime), so it runs
	// alongside the compile instead of after it.
	if err := p.withCdnBuild(ctx,
		p.updateByond,
		p.prepareBuildDir,
		p.compile,
		p.updateRustg,
		p.updateTracyWriter,
	); err != nil {
		return err
	}
	return p.installCdnManifest(ctx)
}

// withCdnBuild runs buildCdn in the background while steps run. Its log is
// held back until steps finish and then replayed (and followed live), so the
// event stream reads in the same order as a sequential build. A failure on
// either side cancels the other; a CDN failure is reported as the build's
// error even if it interrupted the steps.
func (p *Pipeline) withCdnBuild(ctx context.Context, steps ...func(context.Context) error) error {
	mainCtx, cancelMain := context.WithCancel(ctx)
	defer cancelMain()
	cdnCtx, cancelCdn := context.WithCancel(ctx)
	defer cancelCdn()

	cdnEm := newDeferredEmitter(p.em)
	cdnDone := make(chan error, 1)
	go func() {
		err := p.cdnBuild(cdnCtx, cdnEm)
		if err != nil {
			cancelMain()
		}
		cdnDone <- err
	}()

	err := p.sequence(mainCtx, steps...)
	if ctx.Err() != nil || (err != nil && mainCtx.Err() == nil) {
		// Cancelled, or a step failed on its own: the CDN build is moot.
		cancelCdn()
		<-cdnDone
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	// The steps finished, or were stopped by a CDN failure.
	cdnEm.release()
	if cdnErr := <-cdnDone; cdnErr != nil {
		return cdnErr
	}
	return err
}

// deferredEmitter buffers everything it receives until release, then
// replays it to the target and forwards whatever follows.
type deferredEmitter struct {
	mu      sync.Mutex
	target  Emitter
	pending []func(Emitter)
	live    bool
}

func newDeferredEmitter(target Emitter) *deferredEmitter {
	return &deferredEmitter{target: target}
}

func (d *deferredEmitter) do(f func(Emitter)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.live {
		f(d.target)
		return
	}
	d.pending = append(d.pending, f)
}

func (d *deferredEmitter) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.pending {
		f(d.target)
	}
	d.pending, d.live = nil, true
}

func (d *deferredEmitter) Log(line, group string) {
	d.do(func(e Emitter) { e.Log(line, group) })
}

func (d *deferredEmitter) Output(stream, line string) {
	d.do(func(e Emitter) { e.Output(stream, line) })
}

func (d *deferredEmitter) Commit(hash string) {
	d.do(func(e Emitter) { e.Commit(hash) })
}

func (d *deferredEmitter) TestMerge(prID int, commit string, merged bool, conflicts string) {
	d.do(func(e Emitter) { e.TestMerge(prID, commit, merged, conflicts) })
}

func (p *Pipeline) mapSwitchBuild(ctx context.Context) error {
	if err := p.reportCommit(ctx); err != nil {
		return err
	}
	return p.sequence(ctx,
		p.mergeTestMerges,
		p.prepareRsc,
		p.updateByond,
		p.prepareBuildDir,
		p.reuseCdnManifest,
		p.compile,
		p.updateRustg,
		p.updateTracyWriter,
	)
}

func (p *Pipeline) sequence(ctx context.Context, steps ...func(context.Context) error) error {
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pipeline) reportCommit(ctx context.Context) error {
	hash, err := p.repo.Hash(ctx, "")
	if err != nil {
		return err
	}
	p.em.Commit(hash)
	return nil
}

func (p *Pipeline) mergeTestMerges(ctx context.Context) error {
	p.em.Log("Checking for test merges", "Test Merges")
	if len(p.spec.TestMerges) == 0 {
		p.em.Log("None found", "")
		return nil
	}

	p.testMergeBranch = "testmerge-" + strconv.FormatInt(p.deps.Now().Unix(), 10)
	if err := p.repo.CreateAndCheckoutBranch(ctx, p.testMergeBranch); err != nil {
		return err
	}
	for _, tm := range p.spec.TestMerges {
		merged, err := p.mergeTestMerge(ctx, tm)
		if err != nil {
			return err
		}
		if merged {
			p.testMergeSuccesses = append(p.testMergeSuccesses, tm.PRID)
		}
	}
	return nil
}

func (p *Pipeline) mergeTestMerge(ctx context.Context, tm TestMerge) (bool, error) {
	p.em.Log(fmt.Sprintf("Merging PR #%d", tm.PRID), "")
	prBranch := fmt.Sprintf("pr-%d", tm.PRID)

	// Fetches the PR into a branch at its latest head.
	if err := p.repo.FetchPR(ctx, tm.PRID); err != nil {
		return false, err
	}
	if err := p.repo.Checkout(ctx, prBranch); err != nil {
		return false, err
	}

	commit := tm.Commit
	if commit != "" {
		// Move the PR branch to the pinned commit.
		if err := p.repo.ResetToCommit(ctx, commit); err != nil {
			return false, err
		}
	} else {
		// Report the head so goonhub pins it; later builds then don't silently
		// pick up new (unreviewed) commits.
		head, err := p.repo.Hash(ctx, "")
		if err != nil {
			return false, err
		}
		commit = head
	}

	if err := p.repo.Checkout(ctx, p.testMergeBranch); err != nil {
		return false, err
	}

	if err := p.repo.Merge(ctx, prBranch); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		var ce *runner.CommandError
		if !errors.As(err, &ce) {
			return false, err
		}
		conflicted, cerr := p.repo.ConflictedFiles(ctx)
		if cerr != nil {
			return false, cerr
		}
		resolved := false
		if conflicted == "+secret" {
			if resolved, cerr = p.repo.ResolveSecretConflict(ctx); cerr != nil {
				return false, cerr
			}
		}
		if !resolved {
			p.em.Log("Failed to merge due to conflicts", "")
			p.em.TestMerge(tm.PRID, commit, false, conflicted)
			if err := p.repo.AbortMerge(ctx); err != nil {
				return false, err
			}
			return false, nil
		}
		p.em.Log("Merged conflict in +secret", "")
	}

	if err := p.repo.Commit(ctx, "Testmerge "+prBranch); err != nil {
		return false, err
	}
	p.em.TestMerge(tm.PRID, commit, true, "")
	return true, nil
}

func (p *Pipeline) updateByond(ctx context.Context) error {
	p.em.Log("Checking for updates", "Byond")
	return p.deps.Runtimes.EnsureByond(ctx, p.spec.Byond, func(s string) { p.em.Log(s, "") })
}

func (p *Pipeline) defines(ctx context.Context) (string, error) {
	localHash, err := p.repo.Hash(ctx, "")
	if err != nil {
		return "", err
	}
	localAuthor, err := p.repo.Author(ctx, localHash)
	if err != nil {
		return "", err
	}
	originHash, err := p.repo.Hash(ctx, p.spec.Branch)
	if err != nil {
		return "", err
	}
	originAuthor, err := p.repo.Author(ctx, originHash)
	if err != nil {
		return "", err
	}
	return GenerateDefines(p.spec, DefinesInput{
		LocalHash:    localHash,
		LocalAuthor:  localAuthor,
		OriginHash:   originHash,
		OriginAuthor: originAuthor,
		MergedPRs:    p.testMergeSuccesses,
		Now:          p.deps.Now(),
	}), nil
}

func (p *Pipeline) prepareBuildDir(ctx context.Context) error {
	p.em.Log("Preparing build directory", "Build Preparation")
	if err := emptyDir(p.paths.BuildDir, p.deps.PrepareDir); err != nil {
		return err
	}

	p.em.Log("Copying repository to build directory", "")
	if err := p.cmd(ctx, runner.Cmd{
		Name: "rsync",
		Args: []string{"-a", "--exclude=.git", p.paths.RepoDir + "/", p.paths.BuildDir},
	}); err != nil {
		return err
	}

	p.em.Log("Generating build defines", "")
	defines, err := p.defines(ctx)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(p.paths.BuildDir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Readable by the build user, who runs the compiler.
	if err := replaceFile(root, "_std/__build.dm", []byte(defines), 0o644); err != nil {
		return err
	}

	secretConfig := filepath.Join(p.paths.BuildDir, "+secret", "config")
	if rootIsDir(root, "+secret/config") {
		p.em.Log("Merging in secret repository config", "")
		if err := p.cmd(ctx, runner.Cmd{
			Name: "rsync",
			Args: []string{"-a", secretConfig + "/", filepath.Join(p.paths.BuildDir, "config") + "/"},
		}); err != nil {
			return err
		}
	}
	// config.txt secrets are appended at packaging, after the node build.
	return nil
}

// reuseCdnManifest gives map switch builds (which skip the CDN build) the
// manifest from the last full build.
func (p *Pipeline) reuseCdnManifest(context.Context) error {
	cdn, err := os.OpenRoot(p.paths.CdnDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer cdn.Close()
	if !rootIsFile(cdn, "cdn-manifest.json") {
		return nil
	}
	build, err := os.OpenRoot(p.paths.BuildDir)
	if err != nil {
		return err
	}
	defer build.Close()
	return copyFileIn(cdn, "cdn-manifest.json", build, "cdn-manifest.json", 0o644)
}

func (p *Pipeline) compile(ctx context.Context) error {
	p.em.Log("Compiling", "Compilation")
	byondDir := p.deps.Runtimes.ByondDir(p.spec.Byond.Version())
	bin := filepath.Join(byondDir, "bin")
	env := withEnv(p.deps.BaseEnv,
		"PATH="+bin+":"+envValue(p.deps.BaseEnv, "PATH"),
		"LD_LIBRARY_PATH="+bin,
	)
	if err := p.cmd(ctx, runner.Cmd{
		Name:    filepath.Join(bin, "DreamMaker"),
		Args:    []string{"goonstation.dme"},
		Dir:     p.paths.BuildDir,
		Env:     env,
		Timeout: p.deps.CompileTimeout,
	}); err != nil {
		return err
	}
	p.em.Log("Success", "")
	return nil
}

func (p *Pipeline) updateRustg(ctx context.Context) error {
	p.em.Log("Checking for updates", "Rust-G")
	return p.deps.Runtimes.EnsureRustg(ctx, p.spec.RustgVersion, func(s string) { p.em.Log(s, "") })
}

func (p *Pipeline) updateTracyWriter(ctx context.Context) error {
	p.em.Log("Checking for updates", "BYOND Tracy Writer")
	path, err := p.deps.Runtimes.RefreshTracyWriter(ctx, func(s string) { p.em.Log(s, "") })
	if err != nil {
		return err
	}
	// Unpacked into the build so the profiler ships with the game.
	if err := unzip(path, p.paths.BuildDir); err != nil { // confined to BuildDir
		return fmt.Errorf("extract byond-tracy-writer: %w", err)
	}
	p.em.Log("Downloaded latest byond-tracy-writer", "")
	return nil
}

// node_modules is kept in the CDN workspace across builds.
const (
	cdnModules       = "browserassets/node_modules"
	cdnModulesBackup = "browserassets_modules"
)

// buildCdn builds tgui and browserassets in the CDN workspace from the
// checkout. It never touches the build directory, so it can run while the
// game compiles; installCdnManifest copies its manifest in afterwards.
func (p *Pipeline) buildCdn(ctx context.Context, em Emitter) error {
	em.Log("Building CDN", "CDN")
	cdn := p.paths.CdnDir
	if err := p.deps.PrepareDir(cdn); err != nil {
		return err
	}

	em.Log("Preparing build directory", "")
	cdnRoot, err := os.OpenRoot(cdn)
	if err != nil {
		return err
	}
	defer cdnRoot.Close()
	repoRoot, err := os.OpenRoot(p.paths.RepoDir)
	if err != nil {
		return err
	}
	defer repoRoot.Close()

	// Keep node_modules across builds. The backup is only replaced when there
	// is a newer node_modules to take its place, so one left behind by a
	// failed build is reused rather than thrown away.
	if err := saveDir(cdnRoot, cdnModules, cdnModulesBackup); err != nil {
		return err
	}
	for _, d := range []string{"browserassets", "tgui", "+secret"} {
		if err := cdnRoot.RemoveAll(d); err != nil {
			return err
		}
	}
	// Copied by the build user, who owns both trees: the builder never makes
	// directories inside a tree the build user can rearrange.
	if err := p.cmdTo(ctx, em, runner.Cmd{
		Name: "rsync",
		Args: []string{"-a", "--",
			filepath.Join(p.paths.RepoDir, "browserassets"),
			filepath.Join(p.paths.RepoDir, "tgui"),
			cdn + "/"},
	}); err != nil {
		return err
	}
	// +secret/tgui lets the tgui build find secret interfaces relative to its workspace root.
	for _, d := range []string{"browserassets", "tgui"} {
		if !rootIsDir(repoRoot, "+secret/"+d) {
			continue
		}
		src := filepath.Join(p.paths.RepoDir, "+secret", d)
		dst := filepath.Join(cdn, "+secret", d)
		if err := p.cmdTo(ctx, em, runner.Cmd{Name: "mkdir", Args: []string{"-p", "--", dst}}); err != nil {
			return err
		}
		if err := p.cmdTo(ctx, em, runner.Cmd{Name: "rsync", Args: []string{"-a", src + "/", dst + "/"}}); err != nil {
			return err
		}
	}
	if rootIsDir(cdnRoot, "browserassets") {
		if err := restoreDir(cdnRoot, cdnModulesBackup, cdnModules); err != nil {
			return err
		}
	}

	em.Log("Building", "")
	assets := filepath.Join(cdn, "browserassets")
	tgui := filepath.Join(cdn, "tgui")
	yarnEnv := withEnv(p.deps.BaseEnv,
		"YARN_ENABLE_COLORS=false",
		"YARN_ENABLE_PROGRESS_BARS=false",
		"YARN_ENABLE_TELEMETRY=false",
	)
	prodEnv := withEnv(p.deps.BaseEnv, "NODE_ENV=production")

	// The audit and funding requests only print advice and cost a registry
	// round trip on every build.
	if err := p.cmdTo(ctx, em, runner.Cmd{
		Name: "npm", Args: []string{"install", "--no-progress", "--quiet", "--no-audit", "--no-fund"},
		Dir: assets, Env: p.deps.BaseEnv, Timeout: p.deps.NodeInstallTimeout,
	}); err != nil {
		return err
	}
	if err := p.cmdTo(ctx, em, runner.Cmd{Name: "npm", Args: []string{"run", "tgui:manifest"}, Dir: assets, Env: prodEnv}); err != nil {
		return err
	}
	if err := cdnRoot.Rename(
		"browserassets/build/tgui-manifest.json",
		"tgui/packages/tgui/goonstation/cdn-manifest.json",
	); err != nil {
		return err
	}
	if err := p.cmdTo(ctx, em, runner.Cmd{Name: "bin/tgui", Args: []string{"--clean"}, Dir: tgui, Env: yarnEnv}); err != nil {
		return err
	}
	if err := p.cmdTo(ctx, em, runner.Cmd{Name: "bin/tgui", Args: []string{"--build"}, Dir: tgui, Env: yarnEnv}); err != nil {
		return err
	}

	secretSrc := filepath.Join(cdn, "+secret", "browserassets", "src")
	if rootIsDir(cdnRoot, "+secret/browserassets/src") {
		em.Log("Copying secret browserassets", "")
		if err := p.cmdTo(ctx, em, runner.Cmd{
			Name: "rsync", Args: []string{"-rl", secretSrc + "/", filepath.Join(assets, "src") + "/"},
		}); err != nil {
			return err
		}
	}

	if err := p.cmdTo(ctx, em, runner.Cmd{
		Name: "npm", Args: []string{"run", "build"}, Dir: assets,
		Env: withEnv(p.deps.BaseEnv,
			"NODE_ENV=production",
			"CDN_VERSION="+strconv.Itoa(p.spec.CDN.Version),
			"CDN_BASE_URL="+p.spec.CDN.BaseURL,
		),
	}); err != nil {
		return err
	}

	if rootIsFile(cdnRoot, cdnManifest) {
		// Kept for map switch builds (see reuseCdnManifest).
		if err := copyFileIn(cdnRoot, cdnManifest, cdnRoot, "cdn-manifest.json", 0o644); err != nil {
			return err
		}
	}
	em.Log("Built", "")
	return nil
}

const cdnManifest = "browserassets/build/manifest.json"

// installCdnManifest copies the manifest of the CDN build into the game.
func (p *Pipeline) installCdnManifest(context.Context) error {
	cdnRoot, err := os.OpenRoot(p.paths.CdnDir)
	if err != nil {
		return err
	}
	defer cdnRoot.Close()
	if !rootIsFile(cdnRoot, cdnManifest) {
		return nil
	}
	buildRoot, err := os.OpenRoot(p.paths.BuildDir)
	if err != nil {
		return err
	}
	defer buildRoot.Close()
	return copyFileIn(cdnRoot, cdnManifest, buildRoot, "cdn-manifest.json", 0o644)
}

// saveDir moves the directory src aside to backup (both inside root),
// replacing an older backup. It does nothing if src is not a directory.
func saveDir(root *os.Root, src, backup string) error {
	if fi, err := root.Lstat(src); err != nil || !fi.IsDir() {
		return nil
	}
	if err := root.RemoveAll(backup); err != nil {
		return err
	}
	return root.Rename(src, backup)
}

// restoreDir moves a backup made by saveDir back to dst, unless dst exists.
func restoreDir(root *os.Root, backup, dst string) error {
	if fi, err := root.Lstat(backup); err != nil || !fi.IsDir() {
		return nil
	}
	if _, err := root.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return root.Rename(backup, dst)
}

func (p *Pipeline) createGameArtifacts(ctx context.Context) error {
	p.em.Log("Creating game artifacts", "Game Artifact")
	build := p.paths.BuildDir
	out := p.paths.OutDir
	if err := os.MkdirAll(out, 0o750); err != nil {
		return err
	}

	root, err := os.OpenRoot(build)
	if err != nil {
		return err
	}
	defer root.Close()

	// PR details the game can read at runtime.
	p.em.Log("Dumping test merge pull request details", "")
	if err := root.MkdirAll("testmerges", 0o755); err != nil {
		return err
	}
	for _, id := range p.testMergeSuccesses {
		p.dumpPR(ctx, id, root, "testmerges/"+strconv.Itoa(id)+".json")
	}

	// Runtime tool versions so the game startup script picks the right ones.
	p.em.Log("Generating .env.build", "")
	// Files holding secrets are replaced with builder-owned 0600 copies, so
	// the build user (and any test-merged code it left running) can't read
	// them, and they only exist while the build is packaged.
	const envBuild = ".env.build"
	const configTxt = "config/config.txt"
	defer root.Remove(envBuild)
	defer root.Remove(configTxt)
	if err := writePrivate(root, envBuild, []byte(GenerateBuildEnv(p.spec))); err != nil {
		return err
	}
	if p.spec.Config.Secrets != "" {
		p.em.Log("Adding secrets to config", "")
	}
	if err := withSecrets(root, configTxt, p.spec.Config.Secrets); err != nil {
		return err
	}

	p.em.Log("Creating rsc.zip", "")
	if err := p.zipRsc(root, "goonstation.rsc", "goonstation.rsc", filepath.Join(out, ArtifactRsc)); err != nil {
		return fmt.Errorf("create rsc.zip: %w", err)
	}

	p.em.Log("Creating new game build artifact archive", "")
	// Archived by the builder itself: it reads the private secret files and
	// writes artifacts the build user can't reach.
	if err := writeTarGz(ctx, root, ".", gameInclude, []string{"tools/bootstrap/.cache"}, filepath.Join(out, ArtifactGame)); err != nil {
		return fmt.Errorf("create %s: %w", ArtifactGame, err)
	}

	if p.spec.MapSwitch || p.spec.CDN.Upload != nil {
		// Map switches have no CDN build; uploads go straight to object
		// storage (uploadCdn) instead of through cdn.tar.gz.
		return nil
	}
	cdnRoot, err := os.OpenRoot(p.paths.CdnDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer cdnRoot.Close()
	const cdnBuild = "browserassets/build"
	if !rootIsDir(cdnRoot, cdnBuild) {
		return nil
	}
	entries, err := rootReadDir(cdnRoot, cdnBuild)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		p.em.Log("Creating CDN asset archive", "")
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		if err := writeTarGz(ctx, cdnRoot, cdnBuild, names, nil, filepath.Join(out, ArtifactCDN)); err != nil {
			return fmt.Errorf("create %s: %w", ArtifactCDN, err)
		}
		if err := cdnRoot.RemoveAll(cdnBuild); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pipeline) dumpPR(ctx context.Context, id int, root *os.Root, dest string) {
	url := fmt.Sprintf("%s/repos/%s/pulls/%d", strings.TrimRight(p.deps.GitHubAPIURL, "/"), p.spec.Repo, id)
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if p.deps.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.deps.GitHubToken)
	}
	resp, err := p.deps.HTTP.Do(req)
	if err != nil {
		return // not important enough to fail the build
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	f, err := createFresh(root, dest, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = io.Copy(f, io.LimitReader(resp.Body, 10<<20))
}

// cmd runs a command as the build user with the pipeline's defaults and logging.
func (p *Pipeline) cmd(ctx context.Context, c runner.Cmd) error {
	return p.cmdTo(ctx, p.em, c)
}

// cmdTo is cmd, reporting output to em.
func (p *Pipeline) cmdTo(ctx context.Context, em Emitter, c runner.Cmd) error {
	c.Cred = p.deps.BuildCred
	if c.Env == nil {
		c.Env = p.deps.BaseEnv
	}
	if c.Timeout == 0 {
		c.Timeout = p.deps.StepTimeout
	}
	c.LogStdout, c.LogStderr = true, true
	_, err := runner.Run(ctx, c, em.Output)
	return err
}

// artifacts lists this build's outputs with sizes and hashes.
func (p *Pipeline) artifacts() ([]events.Artifact, error) {
	var arts []events.Artifact
	for _, name := range []string{ArtifactGame, ArtifactRsc, ArtifactCDN} {
		path := filepath.Join(p.paths.OutDir, name)
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			if name == ArtifactCDN {
				continue // map switches and asset-less builds have none
			}
			return nil, fmt.Errorf("missing artifact %s", name)
		}
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			return nil, err
		}
		arts = append(arts, events.Artifact{Name: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))})
	}
	return arts, nil
}
