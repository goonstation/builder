// Package gitrepo manages the per-server goonstation checkout, a port of
// goonhub's App\Libraries\GameBuilder\Repo.
//
// The builder keeps a bare mirror of every remote (the goonstation repo and
// its submodules) and is the only process that talks to GitHub, using its
// token through GIT_ASKPASS. Per-server checkouts are clones of those
// mirrors and are operated on as the unprivileged build user, with the mirror
// as their origin, so no process running as the build user ever has the
// token. Test-merged code can rewrite the checkout's .git/config (hooks,
// fsmonitor, credential helpers), but the builder never runs git there.
//
// Other differences from the PHP version:
//   - Mirrors track every branch, so fetching them keeps them current, and
//     never prune objects, which checkouts borrow through alternates.
//   - Mirror updates are serialised across concurrent builds.
//   - PR fetches force-update the local pr-N branch, so force-pushed PRs work.
//   - Only remotes under the configured base (https://github.com) are
//     mirrored, and only submodules listed in the upstream branch's
//     .gitmodules (read from the builder's mirror, never the checkout), so
//     test-merged code cannot choose what the token fetches.
package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"goonstation-builder/internal/runner"
)

// Logger receives builder log lines and command output.
type Logger interface {
	Log(line, group string)
	Output(stream, line string)
}

// Env provides users and environments for git commands.
type Env struct {
	// Base is the environment for checkout commands, run as the build user.
	// With isolation it must set GIT_CONFIG_GLOBAL to a config allowing the
	// builder-owned mirrors (see BuildGitConfig).
	Base []string
	// Cred is the build user; nil runs checkout commands as the builder
	// (development and tests).
	Cred *syscall.Credential
	// MirrorBase is the environment for mirror maintenance, run as the builder.
	MirrorBase []string
	// AskPass is the path of the GIT_ASKPASS helper script.
	AskPass string
	// Token is the GitHub token handed to the helper; may be empty.
	Token string
	// UserName / UserEmail author test merge commits.
	UserName  string
	UserEmail string
	// RemoteBase is prefixed to the repo slug; defaults to https://github.com.
	// Only remotes under it are mirrored.
	RemoteBase string
	// PrepareDir creates a directory the build user can write to. Defaults
	// to os.MkdirAll.
	PrepareDir func(path string) error
}

// AskPassScript is the GIT_ASKPASS helper. It reads the token from the
// environment of the (builder-owned) git process that invoked it.
const AskPassScript = `#!/bin/sh
case "$1" in
  Username*) echo "x-access-token" ;;
  *) echo "$BUILDER_GIT_TOKEN" ;;
esac
`

// BuildGitConfig is the global git config for the build user. The mirrors
// belong to the builder, so git's ownership check must allow them, and
// submodules are fetched from them over the local (file) transport. These
// settings are only honoured from global config: git drops per-command
// config when it starts upload-pack for a local fetch.
const BuildGitConfig = `[safe]
	directory = *
[protocol "file"]
	allow = always
`

// mirrorLocks serialises updates to each mirror.
var mirrorLocks sync.Map // map[string]*sync.Mutex

func lockMirror(path string) func() {
	v, _ := mirrorLocks.LoadOrStore(path, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// Repo is one server's working checkout.
type Repo struct {
	Dir       string // working tree
	SharedDir string // directory of mirrors
	Slug      string // "owner/name" on GitHub
	env       Env
	log       Logger
	timeout   time.Duration
	mirror    string // mirror of the main repo, set by Init
	branch    string // upstream branch being built, set by CheckoutRemote

	// submodules declared by the upstream branch, loaded from the mirror.
	submodules       []submodule
	submodulesLoaded bool
}

type submodule struct {
	key    string // name in .gitmodules
	path   string
	remote string // normalised https remote
}

// New creates a Repo handle. Nothing is touched on disk until Init.
func New(dir, sharedDir, slug string, env Env, log Logger, timeout time.Duration) *Repo {
	if env.PrepareDir == nil {
		env.PrepareDir = func(p string) error { return os.MkdirAll(p, 0o750) }
	}
	return &Repo{Dir: dir, SharedDir: sharedDir, Slug: slug, env: env, log: log, timeout: timeout}
}

// checkoutEnv is the environment for git commands on the checkout.
func (r *Repo) checkoutEnv() []string {
	e := append([]string(nil), r.env.Base...)
	return append(e,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+r.env.UserName,
		"GIT_AUTHOR_EMAIL="+r.env.UserEmail,
		"GIT_COMMITTER_NAME="+r.env.UserName,
		"GIT_COMMITTER_EMAIL="+r.env.UserEmail,
	)
}

type opt struct {
	dir     string
	timeout time.Duration
	logOut  bool
}

// git runs a command on the checkout as the build user. It never has the token.
func (r *Repo) git(ctx context.Context, o opt, args ...string) (string, error) {
	dir := o.dir
	if dir == "" {
		dir = r.Dir
	}
	timeout := o.timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	res, err := runner.Run(ctx, runner.Cmd{
		Name:      "git",
		Args:      args,
		Dir:       dir,
		Env:       r.checkoutEnv(),
		Timeout:   timeout,
		LogStdout: o.logOut,
		LogStderr: true,
		Cred:      r.env.Cred,
	}, r.log.Output)
	return strings.Trim(res.Stdout, " \n\r\t\v\x00\""), err
}

// mirrorGit runs a command on a mirror as the builder, with the token when
// network is set.
func (r *Repo) mirrorGit(ctx context.Context, dir string, timeout time.Duration, network bool, args ...string) error {
	_, err := r.mirrorOutput(ctx, dir, timeout, network, args...)
	return err
}

// mirrorOutput is mirrorGit, returning the command's trimmed stdout.
func (r *Repo) mirrorOutput(ctx context.Context, dir string, timeout time.Duration, network bool, args ...string) (string, error) {
	env := append(append([]string(nil), r.env.MirrorBase...), "GIT_TERMINAL_PROMPT=0")
	if network && r.env.AskPass != "" {
		env = append(env, "GIT_ASKPASS="+r.env.AskPass, "BUILDER_GIT_TOKEN="+r.env.Token)
	}
	res, err := runner.Run(ctx, runner.Cmd{
		Name:      "git",
		Args:      args,
		Dir:       dir,
		Env:       env,
		Timeout:   timeout,
		LogStderr: true,
	}, r.log.Output)
	return strings.TrimSpace(res.Stdout), err
}

func (r *Repo) remoteBase() string {
	if r.env.RemoteBase != "" {
		return strings.TrimRight(r.env.RemoteBase, "/")
	}
	return "https://github.com"
}

// RemoteURL normalises a remote (https URL, scp-style, or host/path) to a
// credential-free https URL without a trailing .git.
func RemoteURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "git@") {
		// git@github.com:owner/repo.git
		s = "https://" + strings.Replace(strings.TrimPrefix(s, "git@"), ":", "/", 1)
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("parse remote %q: %w", raw, err)
	}
	if u.Host == "" || u.Path == "" {
		return "", fmt.Errorf("invalid remote %q", raw)
	}
	path := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	return "https://" + u.Host + path, nil
}

// cloneURL adds the conventional .git suffix to https remotes.
func cloneURL(remote string) string {
	if strings.HasPrefix(remote, "https://") {
		return remote + ".git"
	}
	return remote
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func refSlug(remote string) string {
	s := strings.ToLower(remote)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	return strings.Trim(slugRe.ReplaceAllString(s, "-"), "-")
}

// mirrorPath is where the mirror of remote lives.
func (r *Repo) mirrorPath(remote string) string {
	return filepath.Join(r.SharedDir, refSlug(remote))
}

// updateMirror creates or refreshes the builder-owned bare mirror of remote
// and returns its path.
func (r *Repo) updateMirror(ctx context.Context, remote string) (string, error) {
	if !strings.HasPrefix(remote, r.remoteBase()+"/") {
		return "", fmt.Errorf("refusing to mirror %s: only remotes under %s are allowed", remote, r.remoteBase())
	}
	mirror := r.mirrorPath(remote)
	unlock := lockMirror(mirror)
	defer unlock()

	if _, err := os.Stat(mirror); err == nil {
		// Different remotes can share a slug (owner-name/x and owner/name-x);
		// never serve one remote's mirror for another.
		got, err := r.mirrorOutput(ctx, mirror, 30*time.Second, false, "config", "--get", "remote.origin.url")
		if err != nil {
			return "", fmt.Errorf("read origin of mirror %s: %w", mirror, err)
		}
		if got != cloneURL(remote) {
			return "", fmt.Errorf("mirror %s belongs to %s, not %s", mirror, got, cloneURL(remote))
		}
		return mirror, r.mirrorGit(ctx, mirror, 300*time.Second, true, "fetch", "--prune", "origin")
	}

	r.log.Log("Cloning shared repo, this might take a while", "")
	if err := os.MkdirAll(r.SharedDir, 0o755); err != nil {
		return "", err
	}
	tmp := mirror + ".tmp"
	_ = os.RemoveAll(tmp)
	if err := r.mirrorGit(ctx, r.SharedDir, 900*time.Second, true, "clone", "--bare", cloneURL(remote), tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	for _, kv := range [][2]string{
		// A bare clone has no fetch refspec; track all branches.
		{"remote.origin.fetch", "+refs/heads/*:refs/heads/*"},
		// Checkouts borrow objects through alternates; never delete them.
		{"gc.pruneExpire", "never"},
	} {
		if err := r.mirrorGit(ctx, tmp, 30*time.Second, false, "config", kv[0], kv[1]); err != nil {
			_ = os.RemoveAll(tmp)
			return "", err
		}
	}
	if err := os.Rename(tmp, mirror); err != nil {
		return "", err
	}
	return mirror, nil
}

// Init refreshes the main mirror and clones the checkout if needed. Call
// Setup once the branch to build is checked out.
func (r *Repo) Init(ctx context.Context) error {
	mirror, err := r.updateMirror(ctx, r.remoteBase()+"/"+r.Slug)
	if err != nil {
		return err
	}
	r.mirror = mirror

	// The checkout belongs to the build user, so only remove the lock
	// through a root: a symlinked .git must not redirect the removal.
	if root, err := os.OpenRoot(r.Dir); err == nil {
		_ = root.Remove(".git/index.lock")
		root.Close()
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ".git")); errors.Is(err, os.ErrNotExist) {
		r.log.Log("Cloning new repo", "")
		if err := os.RemoveAll(r.Dir); err != nil {
			return err
		}
		if err := r.env.PrepareDir(r.Dir); err != nil {
			return err
		}
		// --shared borrows the mirror's objects instead of copying them.
		if _, err := r.git(ctx, opt{timeout: 900 * time.Second}, "clone", "--shared", mirror, "."); err != nil {
			return err
		}
	} else if _, err := r.git(ctx, opt{}, "remote", "set-url", "origin", mirror); err != nil {
		return err
	}
	return nil
}

// Setup runs after the build's branch is checked out, so it acts on that
// branch rather than on whatever the previous build (and its test merges)
// left behind: it installs the repo's git hooks and merge drivers, then
// mirrors and initialises the submodules the upstream branch declares.
func (r *Repo) Setup(ctx context.Context, branch string) error {
	// Installs merge drivers used when test merging maps/icons.
	if _, err := runner.Run(ctx, runner.Cmd{
		Name:      "tools/bootstrap/python",
		Args:      []string{"-m", "hooks.install"},
		Dir:       r.Dir,
		Env:       append(append([]string(nil), r.env.Base...), "HOOKS_INCLUDE_TGUI=1", "HOOKS_INCLUDE_BASE=1"),
		Timeout:   r.timeoutOr(120 * time.Second),
		LogStderr: true,
		Cred:      r.env.Cred,
	}, r.log.Output); err != nil {
		return err
	}

	r.branch = branch
	return r.initSubmodules(ctx)
}

func (r *Repo) timeoutOr(d time.Duration) time.Duration {
	if r.timeout > d {
		return r.timeout
	}
	return d
}

func (r *Repo) mainMirror() string {
	if r.mirror != "" {
		return r.mirror
	}
	return r.mirrorPath(r.remoteBase() + "/" + r.Slug)
}

// declaredSubmodules lists the submodules in the upstream branch's
// .gitmodules. It reads that file from the builder-owned mirror, not the
// checkout: the builder fetches each submodule with the token, so the list
// must come from upstream, not from test-merged code.
func (r *Repo) declaredSubmodules(ctx context.Context) ([]submodule, error) {
	if r.submodulesLoaded {
		return r.submodules, nil
	}
	if r.branch == "" {
		return nil, errors.New("no branch checked out")
	}
	mirror := r.mainMirror()
	blob := "refs/heads/" + r.branch + ":.gitmodules"
	if err := r.mirrorGit(ctx, mirror, 30*time.Second, false, "cat-file", "-e", blob); err != nil {
		var ce *runner.CommandError
		if errors.As(err, &ce) {
			r.submodulesLoaded = true
			return nil, nil // the branch has no .gitmodules
		}
		return nil, err
	}
	modConfig := func(args ...string) (string, error) {
		return r.mirrorOutput(ctx, mirror, 30*time.Second, false,
			append([]string{"config", "--blob", blob}, args...)...)
	}
	out, err := modConfig("--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		var ce *runner.CommandError
		if errors.As(err, &ce) && ce.ExitCode == 1 {
			r.submodulesLoaded = true
			return nil, nil // no submodules
		}
		return nil, err
	}
	var subs []submodule
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(strings.TrimPrefix(fields[0], "submodule."), ".path")
		path := fields[1]
		if !filepath.IsLocal(path) {
			return nil, fmt.Errorf("submodule %s has invalid path %q", key, path)
		}
		rawURL, err := modConfig("--get", "submodule."+key+".url")
		if err != nil {
			return nil, err
		}
		remote, err := r.submoduleRemote(rawURL)
		if err != nil {
			return nil, err
		}
		subs = append(subs, submodule{key: key, path: path, remote: remote})
	}
	r.submodules, r.submodulesLoaded = subs, true
	return subs, nil
}

// submoduleRemote normalises a .gitmodules URL. URLs under a non-GitHub
// remote base (local test remotes) are kept as they are.
func (r *Repo) submoduleRemote(raw string) (string, error) {
	base := r.remoteBase()
	if base != "https://github.com" && strings.HasPrefix(raw, base+"/") {
		return strings.TrimSuffix(strings.TrimSuffix(raw, "/"), ".git"), nil
	}
	return RemoteURL(raw)
}

// initSubmodules mirrors and initialises the declared submodules.
func (r *Repo) initSubmodules(ctx context.Context) error {
	subs, err := r.declaredSubmodules(ctx)
	if err != nil {
		return err
	}
	mirrors := make([]string, len(subs))
	for i, sub := range subs {
		if mirrors[i], err = r.updateMirror(ctx, sub.remote); err != nil {
			return err
		}
	}
	// The pinned commits may not be on any branch the mirrors track.
	if err := r.EnsureSubmoduleCommits(ctx, "refs/heads/"+r.branch); err != nil {
		return err
	}
	for i, sub := range subs {
		subMirror := mirrors[i]
		// Point the submodule at the mirror. Set before `submodule init`,
		// which keeps an existing URL.
		if _, err := r.git(ctx, opt{}, "config", "submodule."+sub.key+".url", subMirror); err != nil {
			return err
		}
		if _, err := r.git(ctx, opt{}, "submodule", "init", "--", sub.path); err != nil {
			return err
		}
		if isEmptyDir(filepath.Join(r.Dir, sub.path)) {
			if _, err := r.git(ctx, opt{timeout: 900 * time.Second},
				"submodule", "update", "--reference", subMirror, "--", sub.path); err != nil {
				return err
			}
		} else if _, err := r.git(ctx, opt{dir: filepath.Join(r.Dir, sub.path)}, "remote", "set-url", "origin", subMirror); err != nil {
			return err
		}
	}
	return nil
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// EnsureSubmoduleCommits makes sure the submodule mirrors contain the commits
// that rev (a revision in the main mirror) pins its submodules to.
//
// A submodule can be pinned to a commit that is on no branch (for example
// one only reachable from a pull request), which a branch-tracking mirror
// never has. git would fetch such a commit directly from GitHub, but
// checkouts only talk to the mirrors, so the builder fetches it into the
// mirror by SHA. Checkouts borrow the mirror's objects, so they see it at
// once. It all runs on the builder-owned mirrors, never in the checkout.
func (r *Repo) EnsureSubmoduleCommits(ctx context.Context, rev string) error {
	subs, err := r.declaredSubmodules(ctx)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		subMirror := r.mirrorPath(sub.remote)
		if _, err := os.Stat(subMirror); err != nil {
			continue // not mirrored yet; initSubmodules handles it
		}
		out, err := r.mirrorOutput(ctx, r.mainMirror(), 30*time.Second, false, "ls-tree", rev, "--", sub.path)
		if err != nil {
			var ce *runner.CommandError
			if errors.As(err, &ce) {
				continue // rev isn't in the mirror; the checkout will report it
			}
			return err
		}
		// "160000 commit <sha>\t<path>"
		fields := strings.Fields(out)
		if len(fields) < 3 || fields[1] != "commit" || !shaRe.MatchString(fields[2]) {
			continue
		}
		if err := r.ensureCommit(ctx, sub, subMirror, fields[2]); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) ensureCommit(ctx context.Context, sub submodule, mirror, sha string) error {
	unlock := lockMirror(mirror)
	defer unlock()

	if err := r.mirrorGit(ctx, mirror, 30*time.Second, false, "cat-file", "-e", sha); err == nil {
		return nil
	} else if ctx.Err() != nil {
		return ctx.Err()
	}
	r.log.Log(fmt.Sprintf("Fetching %s commit %s, which is not on a branch", sub.path, sha[:12]), "")
	// Keep it under a ref so the mirror never prunes it.
	ref := "refs/builder/pinned/" + sha
	if err := r.mirrorGit(ctx, mirror, 300*time.Second, true, "fetch", "origin", "+"+sha+":"+ref); err != nil {
		return fmt.Errorf("fetch %s commit %s: %w", sub.path, sha, err)
	}
	return nil
}

func isEmptyDir(path string) bool {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return err == nil && len(entries) == 0
}

// Fetch fetches origin (the mirror, refreshed by Init), including submodules.
func (r *Repo) Fetch(ctx context.Context) error {
	_, err := r.git(ctx, opt{timeout: 300 * time.Second}, "fetch", "--recurse-submodules", "origin")
	return err
}

// Reset hard-resets the current branch (and submodules) to its upstream.
func (r *Repo) Reset(ctx context.Context) error {
	if err := r.EnsureSubmoduleCommits(ctx, "refs/heads/"+r.branch); err != nil {
		return err
	}
	_, err := r.git(ctx, opt{}, "reset", "--recurse-submodules", "--hard", "@{u}")
	return err
}

// Hash returns the commit hash of rev ("@" when empty).
func (r *Repo) Hash(ctx context.Context, rev string) (string, error) {
	if rev == "" {
		rev = "@"
	}
	return r.git(ctx, opt{}, "rev-parse", rev)
}

// Author returns the author name of commit.
func (r *Repo) Author(ctx context.Context, commit string) (string, error) {
	return r.git(ctx, opt{}, "log", "--format=%an", "-n", "1", commit)
}

// Message returns the full commit message of commit.
func (r *Repo) Message(ctx context.Context, commit string) (string, error) {
	return r.git(ctx, opt{}, "log", "--format=%B", "-n", "1", commit)
}

// Checkout checks out an existing local branch.
func (r *Repo) Checkout(ctx context.Context, branch string) error {
	_, err := r.git(ctx, opt{}, "checkout", "--recurse-submodules", branch)
	return err
}

// CheckoutRemote force-checks-out branch tracking origin/branch.
func (r *Repo) CheckoutRemote(ctx context.Context, branch string) error {
	if r.branch != branch {
		r.branch, r.submodules, r.submodulesLoaded = branch, nil, false
	}
	if err := r.EnsureSubmoduleCommits(ctx, "refs/heads/"+branch); err != nil {
		return err
	}
	_, err := r.git(ctx, opt{}, "checkout", "--recurse-submodules", "-f", "-B", branch, "--track", "origin/"+branch)
	return err
}

// CreateAndCheckoutBranch creates branch at HEAD and checks it out.
func (r *Repo) CreateAndCheckoutBranch(ctx context.Context, branch string) error {
	_, err := r.git(ctx, opt{}, "checkout", "--recurse-submodules", "-b", branch)
	return err
}

// FetchPR fetches a pull request head into the mirror, then into the local
// branch pr-<id>.
func (r *Repo) FetchPR(ctx context.Context, prID int) error {
	mirror := r.mirror
	if mirror == "" {
		mirror = r.mirrorPath(r.remoteBase() + "/" + r.Slug)
	}
	ref := fmt.Sprintf("refs/pull/%d/head", prID)
	unlock := lockMirror(mirror)
	err := r.mirrorGit(ctx, mirror, 300*time.Second, true, "fetch", "origin", "+"+ref+":"+ref)
	unlock()
	if err != nil {
		return err
	}
	if err := r.EnsureSubmoduleCommits(ctx, ref); err != nil {
		return err
	}
	_, err = r.git(ctx, opt{}, "fetch", "origin", fmt.Sprintf("+%s:pr-%d", ref, prID))
	return err
}

// ResetToCommit hard-resets the current branch (and submodules) to commit.
func (r *Repo) ResetToCommit(ctx context.Context, commit string) error {
	if err := r.EnsureSubmoduleCommits(ctx, commit); err != nil {
		return err
	}
	_, err := r.git(ctx, opt{}, "reset", "--recurse-submodules", "--hard", commit)
	return err
}

// Merge merges branch without committing.
func (r *Repo) Merge(ctx context.Context, branch string) error {
	_, err := r.git(ctx, opt{}, "merge", "--no-commit", "--no-ff", branch)
	return err
}

// ConflictedFiles lists unmerged paths, one per line.
func (r *Repo) ConflictedFiles(ctx context.Context) (string, error) {
	return r.git(ctx, opt{}, "diff", "--name-only", "--diff-filter=U", "--relative")
}

// ResolveSecretConflict merges the two sides of a conflicting +secret
// submodule pointer inside the submodule. It reports whether every conflict
// is now resolved.
func (r *Repo) ResolveSecretConflict(ctx context.Context) (bool, error) {
	ours, err1 := r.git(ctx, opt{}, "rev-parse", ":2:+secret")
	theirs, err2 := r.git(ctx, opt{}, "rev-parse", ":3:+secret")
	if err1 != nil || err2 != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}

	secret := filepath.Join(r.Dir, "+secret")
	steps := [][]string{
		{"checkout", "--detach", ours},
		{"merge", "--no-commit", "--no-ff", theirs},
		{"commit", "--no-gpg-sign", "-m", "Merge secret refs for testmerge"},
	}
	for _, args := range steps {
		if _, err := r.git(ctx, opt{dir: secret}, args...); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			// The merge may have failed before it started.
			_, _ = r.git(ctx, opt{dir: secret}, "merge", "--abort")
			return false, nil
		}
	}

	if _, err := r.git(ctx, opt{}, "add", "--", "+secret"); err != nil {
		return false, err
	}
	files, err := r.ConflictedFiles(ctx)
	if err != nil {
		return false, err
	}
	return files == "", nil
}

// AbortMerge aborts an in-progress merge.
func (r *Repo) AbortMerge(ctx context.Context) error {
	_, err := r.git(ctx, opt{}, "merge", "--abort")
	return err
}

// Commit commits the staged changes. It skips the pre-commit hook, whose tgui
// rebuild leaves +secret dirty and blocks checking out the next PR; the CDN
// step rebuilds tgui from source anyway.
func (r *Repo) Commit(ctx context.Context, message string) error {
	_, err := r.git(ctx, opt{}, "commit", "--no-verify", "--no-gpg-sign", "-m", message)
	return err
}
