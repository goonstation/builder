package build

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"goonstation-builder/internal/runner"
)

// Runtimes manages the cached BYOND, rust-g and byond-tracy-writer
// downloads under <data>/runtimes, shared by all builds.
type Runtimes struct {
	Dir            string
	ByondBaseURL   string
	RustgBaseURL   string
	TracyWriterURL string
	TmpDir         string
	Client         *http.Client

	locks sync.Map // map[string]*sync.Mutex
}

func (r *Runtimes) lock(key string) func() {
	v, _ := r.locks.LoadOrStore(key, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// ByondDir is the extracted BYOND install for version.
func (r *Runtimes) ByondDir(version string) string {
	return filepath.Join(r.Dir, "byond", version)
}

// ByondArchive is the tar.gz of the BYOND install, served to goonhub.
func (r *Runtimes) ByondArchive(version string) string {
	return filepath.Join(r.Dir, "byond", version+".tar.gz")
}

// RustgArchive is the cached rust-g zip for version.
func (r *Runtimes) RustgArchive(version string) string {
	return filepath.Join(r.Dir, "rustg", version+".zip")
}

// TracyWriterArchive is the cached byond-tracy-writer zip.
func (r *Runtimes) TracyWriterArchive() string {
	return filepath.Join(r.Dir, "byond-tracy-writer", "latest.zip")
}

// EnsureByond downloads and unpacks BYOND if it is not cached yet.
func (r *Runtimes) EnsureByond(ctx context.Context, b Byond, log func(string)) error {
	version := b.Version()
	unlock := r.lock("byond-" + version)
	defer unlock()

	dir := r.ByondDir(version)
	if _, err := os.Stat(filepath.Join(dir, "bin", "DreamMaker")); err == nil {
		if _, err := os.Stat(r.ByondArchive(version)); err == nil {
			log("Already downloaded " + version)
			return nil
		}
	}

	log("Updating")
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	work, err := os.MkdirTemp(r.TmpDir, "byond-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	zipPath := filepath.Join(work, "byond.zip")
	url := fmt.Sprintf("%s/%d/%s_byond_linux.zip", strings.TrimRight(r.ByondBaseURL, "/"), b.Major, version)
	if err := download(ctx, r.Client, url, zipPath); err != nil {
		return err
	}
	if err := unzip(zipPath, work); err != nil {
		return fmt.Errorf("extract BYOND: %w", err)
	}
	extracted := filepath.Join(work, version)
	if err := os.Rename(filepath.Join(work, "byond"), extracted); err != nil {
		return fmt.Errorf("BYOND zip has no byond directory: %w", err)
	}
	// Zip extraction does not restore permissions.
	if err := chmodTree(extracted); err != nil {
		return err
	}

	tmpArchive := r.ByondArchive(version) + ".tmp"
	if _, err := runner.Run(ctx, runner.Cmd{
		Name:    "tar",
		Args:    []string{"czf", tmpArchive, version},
		Dir:     work,
		Env:     []string{"PATH=" + os.Getenv("PATH")},
		Timeout: 5 * time.Minute,
	}, nil); err != nil {
		_ = os.Remove(tmpArchive)
		return err
	}

	_ = os.RemoveAll(dir)
	if err := os.Rename(extracted, dir); err != nil {
		return err
	}
	if err := os.Rename(tmpArchive, r.ByondArchive(version)); err != nil {
		return err
	}
	log("Downloaded " + version)
	return nil
}

// EnsureRustg downloads the rust-g zip if it is missing or invalid.
func (r *Runtimes) EnsureRustg(ctx context.Context, version string, log func(string)) error {
	unlock := r.lock("rustg-" + version)
	defer unlock()

	path := r.RustgArchive(version)
	if validRustgZip(path, version) {
		log("Already downloaded " + version)
		return nil
	}

	log("Updating")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	url := fmt.Sprintf("%s/%s.zip", strings.TrimRight(r.RustgBaseURL, "/"), version)
	if err := download(ctx, r.Client, url, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Overseer requires runtime archives to contain a version directory.
	if !validRustgZip(tmp, version) {
		_ = os.Remove(tmp)
		return fmt.Errorf("Rust-G %s zip does not contain %s/librust_g.so", version, version)
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	log("Downloaded " + version)
	return nil
}

func validRustgZip(path, version string) bool {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return false
	}
	defer zr.Close()
	want := version + "/librust_g.so"
	for _, f := range zr.File {
		if f.Name == want {
			return true
		}
	}
	return false
}

// RefreshTracyWriter re-downloads byond-tracy-writer, falling back to the
// cached copy if the download fails, and returns the archive path.
func (r *Runtimes) RefreshTracyWriter(ctx context.Context, log func(string)) (string, error) {
	unlock := r.lock("tracy")
	defer unlock()

	path := r.TracyWriterArchive()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return "", err
	}
	log("Refreshing latest artifact")
	tmp := path + ".tmp"
	err := download(ctx, r.Client, r.TracyWriterURL, tmp)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if _, statErr := os.Stat(path); statErr != nil {
			return "", err
		}
		log("Download failed, using previously cached byond-tracy-writer: " + err.Error())
	}
	return path, nil
}

// download fetches url to dest, retrying transient failures.
func download(ctx context.Context, client *http.Client, url, dest string) error {
	if client == nil {
		client = http.DefaultClient
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		lastErr = downloadOnce(ctx, client, url, dest)
		if lastErr == nil || ctx.Err() != nil {
			return lastErr
		}
		var se *statusError
		if errors.As(lastErr, &se) && se.code < 500 && se.code != http.StatusTooManyRequests {
			return lastErr
		}
	}
	return lastErr
}

type statusError struct {
	url  string
	code int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("download %s: HTTP %d", e.url, e.code)
}

func downloadOnce(ctx context.Context, client *http.Client, url, dest string) error {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &statusError{url: url, code: resp.StatusCode}
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return fmt.Errorf("download %s: %w", url, err)
	}
	return f.Close()
}

// unzip extracts src into the directory dest. See unzipIn.
func unzip(src, dest string) error {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	return unzipIn(src, root)
}

// unzipIn extracts src into root, rejecting entries that escape it. All
// writes go through root and replace existing files instead of writing
// through them, so links already in the destination can't redirect them.
func unzipIn(src string, root *os.Root) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()

	for _, f := range zr.File {
		name := strings.TrimSuffix(f.Name, "/")
		if name == "" || name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("zip entry %q escapes destination", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
			continue
		}
		if !f.Mode().IsRegular() {
			continue // skip symlinks and other special entries
		}
		if dir := filepath.Dir(name); dir != "." {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		if err := extractFile(f, root, name); err != nil {
			return err
		}
	}
	return nil
}

func extractFile(f *zip.File, root *os.Root, name string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	mode := f.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	out, err := createFresh(root, name, mode|0o444)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// chmodTree makes an extracted BYOND install usable. It is owned by the
// builder and must be readable and executable (not writable) by the build user.
func chmodTree(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		return os.Chmod(path, 0o755)
	})
}
