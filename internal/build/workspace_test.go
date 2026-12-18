package build

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// workspace returns a build-user-style directory, an outside file holding a
// secret, and a root on the directory.
func workspace(t *testing.T) (dir, outside string, root *os.Root) {
	t.Helper()
	base := t.TempDir()
	dir = filepath.Join(base, "build")
	outside = filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("BUILDER_API_TOKEN=secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, outside, root
}

func assertUntouched(t *testing.T, outside string) {
	t.Helper()
	if b, _ := os.ReadFile(outside); string(b) != "BUILDER_API_TOKEN=secret" {
		t.Fatalf("file outside the workspace changed: %q", b)
	}
}

func TestWithSecretsRefusesSymlinkOut(t *testing.T) {
	dir, outside, root := workspace(t)
	if err := os.Symlink(outside, filepath.Join(dir, "config", "config.txt")); err != nil {
		t.Fatal(err)
	}
	if err := withSecrets(root, "config/config.txt", "KEY v"); err == nil {
		b, _ := os.ReadFile(filepath.Join(dir, "config", "config.txt"))
		if strings.Contains(string(b), "BUILDER_API_TOKEN") {
			t.Fatalf("config.txt picked up a file outside the workspace: %q", b)
		}
	}
	assertUntouched(t, outside)
}

func TestWithSecretsRefusesSymlinkedParent(t *testing.T) {
	dir, outside, root := workspace(t)
	if err := os.RemoveAll(filepath.Join(dir, "config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "config")); err != nil {
		t.Fatal(err)
	}
	if err := withSecrets(root, "config/outside", "KEY v"); err == nil {
		t.Fatal("withSecrets followed a symlinked directory out of the workspace")
	}
	assertUntouched(t, outside)
}

func TestCopyFileInDoesNotWriteThroughLinks(t *testing.T) {
	dir, outside, root := workspace(t)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("#!/bin/sh\nevil"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "cdn-manifest.json")); err != nil {
		t.Fatal(err)
	}
	if err := copyFileIn(root, "manifest.json", root, "cdn-manifest.json", 0o644); err != nil {
		t.Fatal(err)
	}
	assertUntouched(t, outside)
	if fi, err := os.Lstat(filepath.Join(dir, "cdn-manifest.json")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("cdn-manifest.json was not replaced with a regular file: %v", err)
	}

	// A hard link is replaced too, not truncated.
	if err := os.Remove(filepath.Join(dir, "cdn-manifest.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(dir, "cdn-manifest.json")); err != nil {
		t.Skip("hard links not permitted here")
	}
	if err := copyFileIn(root, "manifest.json", root, "cdn-manifest.json", 0o644); err != nil {
		t.Fatal(err)
	}
	assertUntouched(t, outside)
}

func TestCopyFileInRefusesSymlinkedSource(t *testing.T) {
	dir, outside, root := workspace(t)
	if err := os.Symlink(outside, filepath.Join(dir, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	if err := copyFileIn(root, "manifest.json", root, "cdn-manifest.json", 0o644); err == nil {
		t.Fatal("copied a file from outside the workspace")
	}
}

func TestZipSingleRefusesSymlinkOut(t *testing.T) {
	dir, outside, root := workspace(t)
	if err := os.Symlink(outside, filepath.Join(dir, "goonstation.rsc")); err != nil {
		t.Fatal(err)
	}
	if err := new(Pipeline).zipRsc(root, "goonstation.rsc", "goonstation.rsc", filepath.Join(t.TempDir(), "rsc.zip")); err == nil {
		t.Fatal("zipped a file from outside the workspace")
	}
}

func TestWriteTarGzStaysInRoot(t *testing.T) {
	dir, outside, root := workspace(t)
	// A symlinked parent directory must not pull outside files in.
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "+secret")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "game.tar.gz")
	err := writeTarGz(context.Background(), root, ".", []string{"+secret/outside", "+secret"}, nil, dst)
	if err == nil {
		for name, content := range readTarGz(t, dst) {
			if strings.Contains(content, "BUILDER_API_TOKEN") {
				t.Fatalf("archived %s from outside the workspace", name)
			}
		}
	}
}

func TestUnzipDoesNotWriteThroughLinks(t *testing.T) {
	dir, outside, root := workspace(t)
	if err := os.Symlink(outside, filepath.Join(dir, "libprof.so")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "lib")); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(t.TempDir(), "tracy.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range []string{"libprof.so", "lib/outside"} {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte("tracy"))
	}
	zw.Close()
	f.Close()

	_ = unzipIn(zipPath, root) // the lib/ entry may be refused; neither may escape
	assertUntouched(t, outside)
}
