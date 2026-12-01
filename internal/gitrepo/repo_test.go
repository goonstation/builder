package gitrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoteURL(t *testing.T) {
	cases := map[string]string{
		"https://github.com/goonstation/goonstation-secret.git": "https://github.com/goonstation/goonstation-secret",
		"git@github.com:goonstation/goonstation-secret.git":     "https://github.com/goonstation/goonstation-secret",
		"github.com/goonstation/goonstation-secret":             "https://github.com/goonstation/goonstation-secret",
		"https://token@github.com/goonstation/secret/":          "https://github.com/goonstation/secret",
	}
	for in, want := range cases {
		got, err := RemoteURL(in)
		if err != nil || got != want {
			t.Errorf("RemoteURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := RemoteURL("not a url"); err == nil {
		t.Error("RemoteURL accepted an invalid remote")
	}
}

func TestCloneURLAndSlug(t *testing.T) {
	if got := cloneURL("https://github.com/a/b"); got != "https://github.com/a/b.git" {
		t.Errorf("cloneURL(https) = %q", got)
	}
	if got := cloneURL("/tmp/remotes/a/b"); got != "/tmp/remotes/a/b" {
		t.Errorf("cloneURL(path) = %q", got)
	}
	if got := refSlug("https://github.com/Goonstation/Goonstation"); got != "github-com-goonstation-goonstation" {
		t.Errorf("refSlug = %q", got)
	}
}

type nopLogger struct{}

func (nopLogger) Log(string, string)    {}
func (nopLogger) Output(string, string) {}

func TestUpdateMirrorRefusesOtherHosts(t *testing.T) {
	r := New(t.TempDir(), t.TempDir(), "goonstation/goonstation", Env{}, nopLogger{}, 0)
	for _, remote := range []string{
		"https://evil.example/goonstation/goonstation-secret",
		"https://github.com.evil.example/x/y",
	} {
		if _, err := r.updateMirror(context.Background(), remote); err == nil {
			t.Errorf("updateMirror(%q) succeeded, want refusal", remote)
		}
	}
}

func gitIn(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func gitEnv(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com",
		"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com",
	}
}

func TestUpdateMirrorRefusesSlugCollision(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	shared := t.TempDir()
	env := gitEnv(t.TempDir())
	// owner/name-x and owner-name/x share the slug github-com-owner-name-x.
	existing := filepath.Join(shared, refSlug("https://github.com/owner/name-x"))
	gitIn(t, shared, env, "init", "-q", "--bare", existing)
	gitIn(t, existing, env, "config", "remote.origin.url", "https://github.com/owner/name-x.git")

	r := New(t.TempDir(), shared, "owner/name-x", Env{MirrorBase: env}, nopLogger{}, 0)
	if _, err := r.updateMirror(context.Background(), "https://github.com/owner-name/x"); err == nil ||
		!strings.Contains(err.Error(), "belongs to") {
		t.Fatalf("updateMirror on a colliding slug: err = %v, want refusal", err)
	}
}

func TestSetupIgnoresSubmodulesOnlyInCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home := t.TempDir()
	env := gitEnv(home)
	base := filepath.Join(t.TempDir(), "remotes")
	up := filepath.Join(base, "goonstation", "goonstation")
	if err := os.MkdirAll(filepath.Join(up, "tools", "bootstrap"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(up, "tools", "bootstrap", "python"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, up, env, "init", "-q", "-b", "master")
	gitIn(t, up, env, "add", "-A")
	gitIn(t, up, env, "commit", "-q", "-m", "initial")
	// Another repo the token could read, which upstream never references.
	other := filepath.Join(base, "goonstation", "private")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, other, env, "init", "-q", "-b", "master")
	gitIn(t, other, env, "commit", "-q", "--allow-empty", "-m", "private")

	shared := t.TempDir()
	r := New(filepath.Join(t.TempDir(), "repo"), shared, "goonstation/goonstation",
		Env{Base: env, MirrorBase: env, RemoteBase: base}, nopLogger{}, 0)
	ctx := context.Background()
	if err := r.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.CheckoutRemote(ctx, "master"); err != nil {
		t.Fatal(err)
	}
	// Test-merged code adds a submodule pointing at the private repo.
	gitmodules := "[submodule \"private\"]\n\tpath = private\n\turl = " + other + "\n"
	if err := os.WriteFile(filepath.Join(r.Dir, ".gitmodules"), []byte(gitmodules), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Setup(ctx, "master"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.mirrorPath(other)); !os.IsNotExist(err) {
		t.Fatal("Setup mirrored a submodule that only the checkout declares")
	}
}
