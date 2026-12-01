package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// cdnFixture is a checkout with stand-ins for npm and bin/tgui, which record
// their calls in log (npm also whether node_modules was already there).
func cdnFixture(t *testing.T) (p *Pipeline, em *fakeEmitter, log string) {
	t.Helper()
	requireTools(t, "rsync", "sh")
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	bin := filepath.Join(base, "bin")
	log = filepath.Join(base, "calls.log")

	writeFile(t, filepath.Join(bin, "npm"), `#!/bin/sh
case "$1 $2" in
  install*)
    if [ -e node_modules/dep ]; then echo "npm cached" >> "$CALLS"; else mkdir -p node_modules/dep; echo "npm download" >> "$CALLS"; fi
    echo "npm args: $*" >> "$CALLS" ;;
  "run tgui:manifest") mkdir -p build && echo '{}' > build/tgui-manifest.json ;;
  "run build") mkdir -p build && echo '{"v":1}' > build/manifest.json ;;
esac
`, 0o755)
	writeFile(t, filepath.Join(repo, "browserassets", "package.json"), "{}", 0o644)
	writeFile(t, filepath.Join(repo, "tgui", "packages", "tgui", "goonstation", "cdn.ts"), "", 0o644)
	writeFile(t, filepath.Join(repo, "tgui", ".yarn", "releases", "yarn.cjs"), "", 0o644)
	writeFile(t, filepath.Join(repo, "tgui", "bin", "tgui"), "#!/bin/sh\necho \"tgui $1\" >> \"$CALLS\"\n", 0o755)
	writeFile(t, filepath.Join(repo, "+secret", "tgui", "secret.tsx"), "secret", 0o644)

	// Commands are looked up on the builder's PATH, not the command's.
	path := bin + ":" + os.Getenv("PATH")
	t.Setenv("PATH", path)
	env := []string{"PATH=" + path, "CALLS=" + log}
	em = &fakeEmitter{}
	p = NewPipeline(validSpec(), Paths{
		RepoDir:  repo,
		BuildDir: filepath.Join(base, "build"),
		CdnDir:   filepath.Join(base, "buildcdn"),
	}, Deps{BaseEnv: env, StepTimeout: time.Minute}, em)
	return p, em, log
}

func TestBuildCdnKeepsNodeModules(t *testing.T) {
	p, em, log := cdnFixture(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := p.buildCdn(ctx, em); err != nil {
			t.Fatalf("build %d: %v", i+1, err)
		}
	}

	calls, _ := os.ReadFile(log)
	got := string(calls)
	for _, want := range []string{"npm download", "npm cached", "--no-audit --no-fund", "tgui --clean", "tgui --build"} {
		if !strings.Contains(got, want) {
			t.Errorf("calls missing %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "npm download") != 1 {
		t.Errorf("node_modules installed from scratch more than once:\n%s", got)
	}

	cdn := p.paths.CdnDir
	if b, _ := os.ReadFile(filepath.Join(cdn, "+secret", "tgui", "secret.tsx")); string(b) != "secret" {
		t.Error("+secret/tgui not copied into the CDN workspace")
	}
	if b, _ := os.ReadFile(filepath.Join(cdn, "cdn-manifest.json")); string(b) != "{\"v\":1}\n" {
		t.Errorf("cdn-manifest.json = %q", b)
	}
	// The checkout itself is left alone.
	if _, err := os.Stat(filepath.Join(p.paths.RepoDir, "browserassets", "node_modules")); err == nil {
		t.Error("dependencies installed into the checkout")
	}

	if err := os.MkdirAll(p.paths.BuildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.installCdnManifest(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(p.paths.BuildDir, "cdn-manifest.json")); string(b) != "{\"v\":1}\n" {
		t.Errorf("build cdn-manifest.json = %q", b)
	}
}

func newConcurrencyPipeline(cdn func(context.Context, Emitter) error) (*Pipeline, *fakeEmitter) {
	em := &fakeEmitter{}
	p := NewPipeline(validSpec(), Paths{}, Deps{}, em)
	p.cdnBuild = cdn
	return p, em
}

func TestWithCdnBuildKeepsLogOrder(t *testing.T) {
	cdnStarted := make(chan struct{})
	p, em := newConcurrencyPipeline(func(ctx context.Context, em Emitter) error {
		em.Log("Building CDN", "CDN")
		close(cdnStarted)
		em.Log("Built", "")
		return nil
	})
	step := func(ctx context.Context) error {
		<-cdnStarted // the CDN build logs before the compile does
		p.em.Log("Compiling", "Compilation")
		return nil
	}
	if err := p.withCdnBuild(context.Background(), step); err != nil {
		t.Fatal(err)
	}
	want := []string{"Compilation|Compiling", "CDN|Building CDN", "|Built"}
	if strings.Join(em.logs, ",") != strings.Join(want, ",") {
		t.Fatalf("logs = %v, want %v", em.logs, want)
	}
}

func TestWithCdnBuildFailureStopsCompile(t *testing.T) {
	cdnErr := errors.New("npm failed")
	p, em := newConcurrencyPipeline(func(ctx context.Context, em Emitter) error {
		em.Log("Building CDN", "CDN")
		return cdnErr
	})
	step := func(ctx context.Context) error {
		<-ctx.Done() // a long compile, interrupted
		return ctx.Err()
	}
	if err := p.withCdnBuild(context.Background(), step); !errors.Is(err, cdnErr) {
		t.Fatalf("err = %v, want the CDN error", err)
	}
	if len(em.logs) != 1 || em.logs[0] != "CDN|Building CDN" {
		t.Fatalf("logs = %v", em.logs)
	}
}

func TestWithCdnBuildCompileFailureStopsCdn(t *testing.T) {
	compileErr := errors.New("compile failed")
	cdnStopped := false
	p, em := newConcurrencyPipeline(func(ctx context.Context, em Emitter) error {
		em.Log("Building CDN", "CDN")
		<-ctx.Done()
		cdnStopped = true
		return ctx.Err()
	})
	step := func(ctx context.Context) error { return compileErr }
	if err := p.withCdnBuild(context.Background(), step); !errors.Is(err, compileErr) {
		t.Fatalf("err = %v, want the compile error", err)
	}
	if !cdnStopped {
		t.Fatal("CDN build still running")
	}
	if len(em.logs) != 0 {
		t.Fatalf("CDN log replayed after a compile failure: %v", em.logs)
	}
}

func TestWithCdnBuildCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p, _ := newConcurrencyPipeline(func(ctx context.Context, em Emitter) error {
		<-ctx.Done()
		return ctx.Err()
	})
	step := func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}
	if err := p.withCdnBuild(ctx, step); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
