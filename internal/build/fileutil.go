package build

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The build and CDN workspaces belong to the build user, who runs
// repo-controlled code and can plant symlinks (and hard links) anywhere in
// them. The builder holds CAP_DAC_OVERRIDE, so any path-based open it does in
// those trees could be redirected to any file in the container. Every
// builder-side access to them therefore goes through an *os.Root, which
// refuses to resolve a path to anything outside the workspace, and files are
// replaced (removed, then created exclusively) rather than truncated, so an
// existing link is never written through.

// rootIsDir reports whether name is a directory inside root.
func rootIsDir(root *os.Root, name string) bool {
	fi, err := root.Stat(name)
	return err == nil && fi.IsDir()
}

// rootIsFile reports whether name is a regular file inside root.
func rootIsFile(root *os.Root, name string) bool {
	fi, err := root.Stat(name)
	return err == nil && fi.Mode().IsRegular()
}

// rootReadDir lists a directory inside root.
func rootReadDir(root *os.Root, name string) ([]fs.DirEntry, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// emptyDir makes path an existing, empty directory, creating it with create
// if it is missing. RemoveAll never follows symlinks, so this cannot reach
// outside path.
func emptyDir(path string, create func(string) error) error {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return create(path)
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(path, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// replaceFile replaces name inside root with a new file holding data. The old
// entry (which may be a symlink or a hard link) is unlinked first and the new
// file is created exclusively, so nothing is ever written through a link.
func replaceFile(root *os.Root, name string, data []byte, perm os.FileMode) error {
	f, err := createFresh(root, name, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// createFresh unlinks name inside root and creates it exclusively.
func createFresh(root *os.Root, name string, perm os.FileMode) (*os.File, error) {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
}

// copyFileIn copies src (inside srcRoot) to dst (inside dstRoot), replacing dst.
func copyFileIn(srcRoot *os.Root, src string, dstRoot *os.Root, dst string, perm os.FileMode) error {
	in, err := srcRoot.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return errors.New(src + " is not a regular file")
	}
	out, err := createFresh(dstRoot, dst, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// withEnv returns base with extra KEY=value entries replacing any existing keys.
func withEnv(base []string, extra ...string) []string {
	override := map[string]bool{}
	for _, kv := range extra {
		override[strings.SplitN(kv, "=", 2)[0]] = true
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		if !override[strings.SplitN(kv, "=", 2)[0]] {
			out = append(out, kv)
		}
	}
	return append(out, extra...)
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// writePrivate replaces name inside root with a new 0600 file owned by the caller.
func writePrivate(root *os.Root, name string, data []byte) error {
	return replaceFile(root, name, data, 0o600)
}

// withSecrets replaces config.txt (inside root) with a private copy that has
// secrets appended, starting on a new line.
func withSecrets(root *os.Root, name, secrets string) error {
	var existing []byte
	if f, err := root.Open(name); err == nil {
		fi, serr := f.Stat()
		if serr == nil && fi.Mode().IsRegular() {
			existing, err = io.ReadAll(f)
		} else if serr == nil {
			err = errors.New(name + " is not a regular file")
		} else {
			err = serr
		}
		f.Close()
		if err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var buf bytes.Buffer
	buf.Write(existing)
	if secrets != "" {
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			buf.WriteByte('\n')
		}
		buf.WriteString(secrets)
	}
	return writePrivate(root, name, buf.Bytes())
}

// zipRsc archives src as name in dst.
// When RSCs are tracked, dst holds the core RSC and the others go next to it.
func (p *Pipeline) zipRsc(root *os.Root, src, name, dst string) error {
	if len(p.rsc) == 0 {
		return p.zipPack(root, src, name, dst, nil)
	}
	for _, k := range p.rsc {
		if err := p.zipPack(root, src, name, filepath.Join(filepath.Dir(dst), k.file), k); err != nil {
			return fmt.Errorf("%s: %w", k.file, err)
		}
	}
	return nil
}

// zipPack hashes the same bytes it archives. A nil pack archives all of src.
func (p *Pipeline) zipPack(root *os.Root, src, name, dst string, k *rscPack) error {
	in, err := root.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New(src + " is not a regular file")
	}

	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(out)
	hdr, err := zip.FileInfoHeader(fi)
	if err != nil {
		out.Close()
		return err
	}
	hdr.Name = name
	hdr.Method = zip.Deflate
	w, err := zw.CreateHeader(hdr)
	if err == nil && k != nil {
		k.resources, err = readManifest(in, w, func(name string) bool { return p.packFor(name) == k })
	} else if err == nil {
		_, err = io.Copy(w, in)
	}
	if err == nil {
		err = zw.Close()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
