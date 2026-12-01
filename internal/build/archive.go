package build

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
)

// writeTarGz writes a gzipped tar of entries to dst. Entries are paths
// relative to base, which is a directory inside root; archive names are
// relative to base too.
//
// It runs inside the builder process rather than shelling out to tar: the
// builder's capabilities let it read the build user's files whatever their
// permissions, which a child process would not inherit. Because of those
// capabilities every lookup goes through root, so a symlink planted in the
// workspace (as an entry, a parent directory or base itself) can't make it
// archive files from elsewhere. Symlinks are archived as symlinks.
//
// Like the PHP builder's `tar --ignore-failed-read`, entries that don't exist
// are skipped. Paths equal to or under an exclude prefix are left out.
// Ownership is not recorded.
func writeTarGz(ctx context.Context, root *os.Root, base string, entries, exclude []string, dst string) error {
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	excluded := func(rel string) bool {
		for _, ex := range exclude {
			if rel == ex || strings.HasPrefix(rel, ex+"/") {
				return true
			}
		}
		return false
	}

	var walk func(rel string) error
	walk = func(rel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if excluded(rel) {
			return nil
		}
		full := path.Join(base, rel)
		fi, err := root.Lstat(full)
		if err != nil {
			return err
		}
		if err := addToTar(tw, root, full, rel, fi); err != nil {
			return err
		}
		if !fi.IsDir() {
			return nil
		}
		children, err := rootReadDir(root, full)
		if err != nil {
			return err
		}
		names := make([]string, len(children))
		for i, c := range children {
			names[i] = c.Name()
		}
		sort.Strings(names)
		for _, name := range names {
			if err := walk(rel + "/" + name); err != nil {
				return err
			}
		}
		return nil
	}

	for _, entry := range entries {
		if _, err := root.Lstat(path.Join(base, entry)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := walk(path.Clean(entry)); err != nil {
			return err
		}
	}

	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

func addToTar(tw *tar.Writer, root *os.Root, full, name string, fi fs.FileInfo) error {
	var link string
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		var err error
		if link, err = root.Readlink(full); err != nil {
			return err
		}
	case fi.IsDir(), fi.Mode().IsRegular():
	default:
		return nil // sockets, devices, fifos
	}

	hdr, err := tar.FileInfoHeader(fi, link)
	if err != nil {
		return err
	}
	hdr.Name = name
	if fi.IsDir() {
		hdr.Name += "/"
	}
	hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	src, err := root.Open(full)
	if err != nil {
		return err
	}
	defer src.Close()
	// The file may have been swapped since Lstat; only archive what was seen.
	if sfi, err := src.Stat(); err != nil {
		return err
	} else if !os.SameFile(fi, sfi) {
		return errors.New("file changed while archiving: " + name)
	}
	n, err := io.Copy(tw, src)
	if err != nil {
		return err
	}
	if n != fi.Size() {
		return errors.New("file changed while archiving: " + name)
	}
	return nil
}
