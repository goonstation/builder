package build

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteTarGz(t *testing.T) {
	root := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(root, "tools", "bootstrap", ".cache", "venv"), 0o755))
	must(os.WriteFile(filepath.Join(root, "tools", "bootstrap", ".cache", "venv", "x"), []byte("skip"), 0o644))
	must(os.WriteFile(filepath.Join(root, "tools", "keep.sh"), []byte("keep"), 0o755))
	must(os.WriteFile(filepath.Join(root, "goonstation.dmb"), []byte("dmb"), 0o600))
	must(os.Symlink("goonstation.dmb", filepath.Join(root, "link")))

	dst := filepath.Join(t.TempDir(), "out.tar.gz")
	entries := []string{"goonstation.dmb", "tools", "missing-entry", "link"}
	r, err := os.OpenRoot(root)
	must(err)
	defer r.Close()
	must(writeTarGz(context.Background(), r, ".", entries, []string{"tools/bootstrap/.cache"}, dst))

	files := readTarGz(t, dst)
	if files["goonstation.dmb"] != "dmb" || files["tools/keep.sh"] != "keep" {
		t.Fatalf("archive files = %v", files)
	}
	for name := range files {
		if filepath.Base(filepath.Dir(name)) == "venv" {
			t.Fatalf("excluded path archived: %s", name)
		}
	}
	if _, err := os.Stat(dst + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temporary file left behind")
	}
}

func TestWriteTarGzCancelled(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dst := filepath.Join(t.TempDir(), "out.tar.gz")
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := writeTarGz(ctx, r, ".", []string{"a"}, nil, dst); err == nil {
		t.Fatal("expected cancellation error")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("partial archive left behind")
	}
}
