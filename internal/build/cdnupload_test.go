package build

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"goonstation-builder/internal/objstore"
)

type storedObject struct {
	body string
	opts objstore.PutOptions
}

type fakeStore struct {
	mu        sync.Mutex
	existing  map[string]struct{}
	puts      map[string]storedObject
	listed    []string
	deleted   []string
	deleteErr error
	// failures makes the next n puts of a key fail with err.
	failures map[string]int
	err      error
}

func newFakeStore(existing ...string) *fakeStore {
	s := &fakeStore{existing: map[string]struct{}{}, puts: map[string]storedObject{}, failures: map[string]int{}}
	for _, k := range existing {
		s.existing[k] = struct{}{}
	}
	return s
}

func (s *fakeStore) List(_ context.Context, prefix string) (map[string]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listed = append(s.listed, prefix)
	out := map[string]struct{}{}
	for k := range s.existing {
		if strings.HasPrefix(k, prefix) {
			out[k] = struct{}{}
		}
	}
	return out, nil
}

func (s *fakeStore) Put(_ context.Context, key string, body io.ReadSeeker, size int64, opts objstore.PutOptions) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failures[key] > 0 {
		s.failures[key]--
		return s.err
	}
	if int64(len(b)) != size {
		return io.ErrUnexpectedEOF
	}
	s.existing[key] = struct{}{}
	s.puts[key] = storedObject{string(b), opts}
	return nil
}

func (s *fakeStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deleted = append(s.deleted, key)
	delete(s.existing, key)
	return nil
}

func uploadFixture(t *testing.T, mapSwitch bool, store CDNStore) (*Pipeline, *fakeEmitter, string) {
	t.Helper()
	base := t.TempDir()
	cdn := filepath.Join(base, "buildcdn")
	out := filepath.Join(base, "out")
	build := filepath.Join(cdn, "browserassets", "build")
	writeFile(t, filepath.Join(build, "manifest.json"), "{}", 0o644)
	writeFile(t, filepath.Join(build, "css", "style.1234abcd.css"), "body{}", 0o644)
	writeFile(t, filepath.Join(build, "images", "a b.89abcdef.png"), "png", 0o644)
	writeFile(t, filepath.Join(build, "js", "old.00000000.js"), "old", 0o644)
	writeFile(t, filepath.Join(build, "nested", "manifest.json"), "{}", 0o644)
	writeFile(t, filepath.Join(base, "outside.txt"), "secret", 0o644)
	if err := os.Symlink(filepath.Join(base, "outside.txt"), filepath.Join(build, "link.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(out, ArtifactRsc), "rsc-bytes", 0o640)

	spec := validSpec()
	spec.MapSwitch = mapSwitch
	spec.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: "rsc/main1/1234.zip"}
	em := &fakeEmitter{}
	p := NewPipeline(spec, Paths{CdnDir: cdn, OutDir: out, RepoDir: filepath.Join(base, "repo")},
		Deps{CDNStore: store}, em)
	return p, em, build
}

func TestUploadCdnUploadsNewAssetsAndRsc(t *testing.T) {
	store := newFakeStore("main1/js/old.00000000.js", "main2/css/style.1234abcd.css")
	p, em, build := uploadFixture(t, false, store)

	if err := p.uploadCdn(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"main1/css/style.1234abcd.css":  "text/css; charset=utf-8",
		"main1/images/a b.89abcdef.png": "image/png",
		"main1/nested/manifest.json":    "application/json",
		"rsc/main1/1234.zip":            "application/zip",
	}
	if len(store.puts) != len(want) {
		t.Fatalf("puts = %v", store.puts)
	}
	for key, ctype := range want {
		obj, ok := store.puts[key]
		if !ok {
			t.Errorf("missing upload %s", key)
			continue
		}
		if obj.opts.ContentType != ctype || obj.opts.CacheControl != immutableCache {
			t.Errorf("%s opts = %+v", key, obj.opts)
		}
	}
	if store.puts["rsc/main1/1234.zip"].body != "rsc-bytes" {
		t.Errorf("rsc body = %q", store.puts["rsc/main1/1234.zip"].body)
	}
	if len(store.listed) != 1 || store.listed[0] != "main1/" {
		t.Errorf("listed = %v", store.listed)
	}
	if _, err := os.Stat(build); !os.IsNotExist(err) {
		t.Errorf("build output not removed: %v", err)
	}
	logs := strings.Join(em.logs, "\n")
	if !strings.Contains(logs, "CDN Upload|Uploading CDN files") || !strings.Contains(logs, "4 assets, 3 new") {
		t.Errorf("logs:\n%s", logs)
	}
}

func TestUploadCdnMapSwitchUploadsOnlyRsc(t *testing.T) {
	store := newFakeStore()
	p, _, build := uploadFixture(t, true, store)

	if err := p.uploadCdn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.puts) != 1 || len(store.listed) != 0 {
		t.Fatalf("puts = %v listed = %v", store.puts, store.listed)
	}
	if _, ok := store.puts["rsc/main1/1234.zip"]; !ok {
		t.Fatal("rsc not uploaded")
	}
	if _, err := os.Stat(build); err != nil {
		t.Errorf("map switch touched the CDN workspace: %v", err)
	}
}

func TestUploadCdnRetriesServerErrors(t *testing.T) {
	store := newFakeStore()
	store.err = &objstore.Error{Status: 500}
	store.failures["rsc/main1/1234.zip"] = 1
	p, _, _ := uploadFixture(t, true, store)

	if err := p.uploadCdn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.puts["rsc/main1/1234.zip"]; !ok {
		t.Fatal("rsc not uploaded after retry")
	}
}

func TestUploadCdnFailsOnAuthErrors(t *testing.T) {
	store := newFakeStore()
	store.err = &objstore.Error{Status: 403, Code: "AccessDenied"}
	store.failures["rsc/main1/1234.zip"] = 1
	p, _, _ := uploadFixture(t, true, store)

	err := p.uploadCdn(context.Background())
	if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("err = %v", err)
	}
}

func TestUploadCdnWithoutStoreFails(t *testing.T) {
	p, _, _ := uploadFixture(t, false, nil)
	err := p.uploadCdn(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
}

func TestUploadCdnSkippedWithoutUploadSpec(t *testing.T) {
	store := newFakeStore()
	p, _, _ := uploadFixture(t, false, store)
	p.spec.CDN.Upload = nil
	if err := p.uploadCdn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.puts) != 0 {
		t.Fatalf("puts = %v", store.puts)
	}
}

func TestContentTypeFallsBack(t *testing.T) {
	if got := contentType("x.unknownext"); got != "application/octet-stream" {
		t.Errorf("got %s", got)
	}
	if got := contentType("FONT.WOFF2"); got != "font/woff2" {
		t.Errorf("got %s", got)
	}
}

func TestUploadCdnPerServerRsc(t *testing.T) {
	store := newFakeStore()
	const key = "rsc-shared/main1/rsc.zip"
	for i, body := range []string{"full", "map switch"} {
		spec := validSpec()
		spec.MapSwitch = i == 1
		spec.BuildID += int64(i)
		oldKey := fmt.Sprintf("rsc/main1/%d.zip", spec.BuildID)
		spec.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: oldKey}
		spec.CDN.PreloadRscURL = "https://cdn.example/files/" + oldKey + "?v=1"
		if err := spec.Validate(); err != nil {
			t.Fatal(err)
		}
		p := NewPipeline(spec, Paths{OutDir: t.TempDir(), CdnDir: t.TempDir(), RscDir: t.TempDir()}, Deps{CDNStore: store, PerServerRsc: true}, &fakeEmitter{})
		if err := p.prepareRsc(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Stand in for zipRsc, which records what the core RSC contains.
		core := p.rsc[0]
		core.resources = manifest{"test": {SHA256: body}}
		if got := p.spec.CDN.PreloadRscURL; got != "https://cdn.example/files/rsc-shared/main1/rsc.zip?v=1" {
			t.Fatalf("preload URL = %q", got)
		}
		if spec.CDN.Upload.RscKey != oldKey {
			t.Fatal("changed original request")
		}
		writeFile(t, filepath.Join(p.paths.OutDir, ArtifactRsc), body, 0o640)
		if err := p.uploadCdn(t.Context()); err != nil {
			t.Fatal(err)
		}
		obj := store.puts[key]
		if obj.body != body || obj.opts.CacheControl != "public, no-cache" || obj.opts.ContentType != "application/zip" {
			t.Fatalf("unexpected archive: %+v", obj)
		}
	}
	if len(store.puts) != 1 {
		t.Fatalf("unexpected uploads: %v", store.puts)
	}
}
