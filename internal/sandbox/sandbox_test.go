package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goonstation-builder/internal/runner"
)

func TestWithoutIsolation(t *testing.T) {
	u := Users{Isolate: false, BuildUID: 1000, BuildGID: 1000}
	if u.Cred() != nil {
		t.Fatal("Cred() should be nil without isolation")
	}
	if err := u.Check(context.Background()); err != nil {
		t.Fatalf("Check() = %v", err)
	}
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := u.PrepareDir(dir); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("PrepareDir did not create %s", dir)
	}
	if n, err := u.KillStrays(); n != 0 || err != nil {
		t.Fatalf("KillStrays() = %d, %v", n, err)
	}
}

func TestCheckRejectsSameUser(t *testing.T) {
	u := Users{Isolate: true, BuildUID: os.Getuid(), BuildGID: os.Getgid() + 1}
	err := u.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "same as the build user") {
		t.Fatalf("Check() = %v", err)
	}
}

func TestCheckReportsMissingCapabilities(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root can always switch users")
	}
	u := Users{Isolate: true, BuildUID: os.Getuid() + 12345, BuildGID: os.Getgid() + 12345}
	err := u.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "CAP_SETUID") {
		t.Fatalf("Check() = %v", err)
	}
}

func TestKillUserRefusesOwnUID(t *testing.T) {
	if _, err := runner.KillUser(os.Getuid()); err == nil {
		t.Fatal("KillUser accepted the caller's own uid")
	}
	if _, err := runner.KillUser(0); err == nil {
		t.Fatal("KillUser accepted uid 0")
	}
}

func TestClaimTreeWithoutIsolationIsNoop(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "x")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (Users{}).ClaimTree(dir, true); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode changed to %v", fi.Mode().Perm())
	}
}
