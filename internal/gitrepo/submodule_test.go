package gitrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type subGit struct {
	t   *testing.T
	env []string
}

func (g subGit) run(dir string, args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = g.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// offBranchCommit adds a commit to repo that is reachable only from a pull
// request ref (like a squash-merged or unmerged secret PR) and returns it.
func offBranchCommit(g subGit, repo, file string, pr int) string {
	g.run(repo, "checkout", "-q", "-b", "tmp-branch")
	writeFile(g.t, filepath.Join(repo, file), file+"\n", 0o644)
	g.run(repo, "add", "-A")
	g.run(repo, "commit", "-q", "-m", file)
	sha := g.run(repo, "rev-parse", "HEAD")
	g.run(repo, "update-ref", "refs/pull/"+strconv.Itoa(pr)+"/head", sha)
	g.run(repo, "checkout", "-q", "master")
	g.run(repo, "branch", "-q", "-D", "tmp-branch")
	return sha
}

// pinSecret points the main repo's +secret gitlink at sha and commits.
func pinSecret(g subGit, main, sha string) {
	g.run(main, "update-index", "--add", "--cacheinfo", "160000,"+sha+",+secret")
	g.run(main, "commit", "-q", "-m", "pin secret "+sha[:7])
}

func TestSubmodulePinnedToOffBranchCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home := t.TempDir()
	gitconfig := filepath.Join(home, "build-gitconfig")
	writeFile(t, gitconfig, BuildGitConfig, 0o644)
	g := subGit{t: t, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com",
		"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com",
	}}

	// A local stand-in for GitHub. file:// URLs make git use the fetch
	// protocol, so a clone only gets commits reachable from branches (a
	// plain path would copy every object and hide the bug).
	root := filepath.Join(t.TempDir(), "remotes")
	base := "file://" + root
	secret := filepath.Join(root, "goonstation", "secret")
	main := filepath.Join(root, "goonstation", "goonstation")
	for _, d := range []string{secret, main} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		g.run(d, "init", "-q", "-b", "master")
	}

	writeFile(t, filepath.Join(secret, "base.txt"), "base\n", 0o644)
	g.run(secret, "add", "-A")
	g.run(secret, "commit", "-q", "-m", "base")
	// GitHub serves any reachable commit by SHA; local git needs this setting.
	g.run(secret, "config", "uploadpack.allowReachableSHA1InWant", "true")
	pinned1 := offBranchCommit(g, secret, "pr7.txt", 7)

	writeFile(t, filepath.Join(main, "tools/bootstrap/python"), "#!/bin/sh\nexit 0\n", 0o755)
	writeFile(t, filepath.Join(main, ".gitmodules"),
		"[submodule \"+secret\"]\n\tpath = +secret\n\turl = "+base+"/goonstation/secret.git\n", 0o644)
	g.run(main, "add", "-A")
	g.run(main, "commit", "-q", "-m", "initial")
	pinSecret(g, main, pinned1)

	data := t.TempDir()
	env := Env{
		Base:       append(append([]string(nil), g.env...), "GIT_CONFIG_GLOBAL="+gitconfig),
		MirrorBase: g.env,
		UserName:   "robuddybot",
		UserEmail:  "robuddybot@example.com",
		RemoteBase: base,
	}
	shared := filepath.Join(data, "shared-git")
	checkout := filepath.Join(data, "repo")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	build := func() *Repo {
		t.Helper()
		r := New(checkout, shared, "goonstation/goonstation", env, nopLogger{}, time.Minute)
		for _, step := range []func() error{
			func() error { return r.Init(ctx) },
			func() error { return r.CheckoutRemote(ctx, "master") },
			func() error { return r.Setup(ctx, "master") },
			func() error { return r.Fetch(ctx) },
			func() error { return r.Reset(ctx) },
		} {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
		return r
	}

	// First build: the submodule is cloned at a commit on no branch.
	build()
	if got := g.run(filepath.Join(checkout, "+secret"), "rev-parse", "HEAD"); got != pinned1 {
		t.Fatalf("+secret at %s, want %s", got, pinned1)
	}
	secretMirror := filepath.Join(shared, refSlug(base+"/goonstation/secret"))
	if got := g.run(secretMirror, "rev-parse", "refs/builder/pinned/"+pinned1); got != pinned1 {
		t.Fatalf("mirror did not keep the pinned commit: %s", got)
	}

	// Next build: upstream re-pins to another off-branch commit, and the
	// existing checkout must move to it.
	pinned2 := offBranchCommit(g, secret, "pr8.txt", 8)
	pinSecret(g, main, pinned2)
	build()
	if got := g.run(filepath.Join(checkout, "+secret"), "rev-parse", "HEAD"); got != pinned2 {
		t.Fatalf("+secret at %s after re-pin, want %s", got, pinned2)
	}
	if _, err := os.Stat(filepath.Join(checkout, "+secret", "pr8.txt")); err != nil {
		t.Fatalf("submodule working tree not updated: %v", err)
	}
}
