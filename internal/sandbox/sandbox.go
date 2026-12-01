// Package sandbox separates the builder (which holds the API token, the
// GitHub token and build secrets) from the unprivileged build user that runs
// repo-controlled code: git operations on checkouts, hooks, DreamMaker and the
// node builds.
//
// The builder needs CAP_SETUID/CAP_SETGID to start commands as the build
// user, CAP_KILL to stop them, and CAP_CHOWN/CAP_FOWNER/CAP_DAC_OVERRIDE to
// manage the build user's directories. The Docker image grants these as file
// capabilities on the binary, so the service itself runs as a normal user.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"goonstation-builder/internal/runner"
)

// Users describes who runs what.
type Users struct {
	// Isolate is false in development, where everything runs as the builder.
	Isolate  bool
	BuildUID int
	BuildGID int
}

// Cred is the credential for build commands, or nil without isolation.
func (u Users) Cred() *syscall.Credential {
	if !u.Isolate {
		return nil
	}
	return &syscall.Credential{Uid: uint32(u.BuildUID), Gid: uint32(u.BuildGID), Groups: []uint32{}}
}

// Check verifies that isolation works: the build user differs from the
// builder and the builder can start processes as it.
func (u Users) Check(ctx context.Context) error {
	if !u.Isolate {
		return nil
	}
	if os.Getuid() == u.BuildUID {
		return fmt.Errorf("the builder runs as uid %d, the same as the build user; run it as a different user", u.BuildUID)
	}
	if os.Getgid() == u.BuildGID {
		return fmt.Errorf("the builder's group %d is the build user's group; use a different group", u.BuildGID)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := runner.Run(ctx, runner.Cmd{
		Name: "id", Args: []string{"-u"},
		Env:  []string{"PATH=/usr/bin:/bin"},
		Cred: u.Cred(),
	}, nil)
	if err != nil {
		return fmt.Errorf("cannot run commands as build uid %d (the builder needs CAP_SETUID and CAP_SETGID; "+
			"use the provided image without no-new-privileges, or set BUILDER_ISOLATE=false for development): %w", u.BuildUID, err)
	}
	if got := strings.TrimSpace(res.Stdout); got != strconv.Itoa(u.BuildUID) {
		return fmt.Errorf("build command ran as uid %s, want %d", got, u.BuildUID)
	}
	return nil
}

// PrepareDir creates path and any missing parents, giving every directory it
// creates to the build user. An existing path is also handed to the build
// user (non-recursively) if it isn't already theirs.
func (u Users) PrepareDir(path string) error {
	path = filepath.Clean(path)
	var missing []string
	for p := path; ; p = filepath.Dir(p) {
		if _, err := os.Lstat(p); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	if !u.Isolate {
		return nil
	}
	for _, p := range append(missing, path) {
		if err := u.ownBuild(p); err != nil {
			return err
		}
	}
	return nil
}

func (u Users) ownBuild(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == u.BuildUID && int(st.Gid) == u.BuildGID {
		return nil
	}
	return os.Lchown(path, u.BuildUID, u.BuildGID)
}

// BuilderDir creates path (mode perm) owned by the builder, reclaiming it
// non-recursively if something else owns it.
func (u Users) BuilderDir(path string, perm os.FileMode) error {
	if err := os.MkdirAll(path, perm); err != nil {
		return err
	}
	if !u.Isolate {
		return nil
	}
	if err := os.Lchown(path, os.Getuid(), os.Getgid()); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}

// ClaimTree makes everything under root owned by the builder. With readable,
// the build user may read files and traverse directories (but not write);
// otherwise group and other permissions are removed. It repairs data written
// before isolation was enabled and is cheap when nothing needs changing.
func (u Users) ClaimTree(root string, readable bool) error {
	if !u.Isolate {
		return nil
	}
	uid, gid := os.Getuid(), os.Getgid()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && (int(st.Uid) != uid || int(st.Gid) != gid) {
			if err := os.Lchown(path, uid, gid); err != nil {
				return err
			}
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil
		}
		mode := fi.Mode().Perm()
		want := mode &^ 0o022 // never writable by others
		if readable {
			want |= 0o044
			if fi.IsDir() || mode&0o100 != 0 {
				want |= 0o011
			}
		} else {
			want &^= 0o077
		}
		if want != mode {
			return os.Chmod(path, want)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// KillStrays stops every process of the build user. Call it only when no
// build is running.
func (u Users) KillStrays() (int, error) {
	if !u.Isolate {
		return 0, nil
	}
	return runner.KillUser(u.BuildUID)
}
