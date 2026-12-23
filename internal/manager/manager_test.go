package manager

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"goonstation-builder/internal/build"
	"goonstation-builder/internal/events"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func spec(id int64, server string) *build.Spec {
	return &build.Spec{BuildID: id, ServerID: server, Config: build.Config{Secrets: "S"}}
}

// blockingExec runs until cancelled or released.
func blockingExec(release <-chan struct{}) Executor {
	return func(ctx context.Context, b *Build, em build.Emitter) events.Event {
		em.Log("working", "Compilation")
		select {
		case <-ctx.Done():
			return events.Event{Status: events.StatusCancelled}
		case <-release:
			return events.Event{Status: events.StatusSucceeded}
		}
	}
}

func waitDone(t *testing.T, b *Build) {
	t.Helper()
	select {
	case <-b.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("build %s did not finish", b.ID)
	}
}

func TestOneBuildPerServer(t *testing.T) {
	release := make(chan struct{})
	m := New(t.TempDir(), 2, 3, blockingExec(release), quiet)

	b, err := m.Start(spec(1, "main1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(spec(2, "main1")); !errors.Is(err, ErrServerBusy) {
		t.Fatalf("second build on same server: err = %v, want ErrServerBusy", err)
	}
	other, err := m.Start(spec(3, "main2"))
	if err != nil {
		t.Fatalf("build on other server: %v", err)
	}

	close(release)
	waitDone(t, b)
	waitDone(t, other)

	if _, err := m.Start(spec(1, "main1")); !errors.Is(err, ErrExists) {
		t.Fatalf("reusing build id: err = %v, want ErrExists", err)
	}
	if _, err := m.Start(spec(4, "main1")); err != nil {
		t.Fatalf("new build after finish: %v", err)
	}
}

func TestCancel(t *testing.T) {
	m := New(t.TempDir(), 2, 3, blockingExec(make(chan struct{})), quiet)
	b, err := m.Start(spec(10, "main1"))
	if err != nil {
		t.Fatal(err)
	}

	if found, running := m.Cancel(b.ID); !found || !running {
		t.Fatalf("Cancel = %v, %v", found, running)
	}
	waitDone(t, b)
	if r := b.Log.Result(); r == nil || r.Status != events.StatusCancelled {
		t.Fatalf("result = %+v", r)
	}
	if found, running := m.Cancel(b.ID); !found || running {
		t.Fatalf("Cancel after finish = %v, %v", found, running)
	}
	if found, _ := m.Cancel("999"); found {
		t.Fatal("Cancel of unknown build reported found")
	}
	if b.Spec.Config.Secrets != "" {
		t.Fatal("secrets were not cleared after the build finished")
	}
}

func TestConcurrencyLimitQueuesBuilds(t *testing.T) {
	release := make(chan struct{})
	m := New(t.TempDir(), 1, 3, blockingExec(release), quiet)
	first, _ := m.Start(spec(1, "a"))
	second, _ := m.Start(spec(2, "b"))

	deadline := time.Now().Add(5 * time.Second)
	for {
		evs, _, _ := second.Log.Since(0)
		if len(evs) > 0 {
			if evs[0].Line != "Waiting for a free build slot" {
				t.Fatalf("first event = %+v", evs[0])
			}
			if len(evs) > 1 {
				t.Fatal("queued build started before a slot was free")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queued build logged nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}

	close(release)
	waitDone(t, first)
	waitDone(t, second)
	if r := second.Log.Result(); r.Status != events.StatusSucceeded {
		t.Fatalf("queued build result = %+v", r)
	}
}

func TestPruneKeepsNewestBuilds(t *testing.T) {
	dir := t.TempDir()
	release := make(chan struct{})
	close(release)
	m := New(dir, 2, 2, blockingExec(release), quiet)

	for id := int64(1); id <= 4; id++ {
		b, err := m.Start(spec(id, "main1"))
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, b)
	}
	for id, want := range map[int64]bool{1: false, 2: false, 3: true, 4: true} {
		_, ok := m.Get(strconv.FormatInt(id, 10))
		_, statErr := os.Stat(filepath.Join(dir, "servers", "main1", "builds", strconv.FormatInt(id, 10)))
		if ok != want || (statErr == nil) != want {
			t.Errorf("build %d: registered=%v onDisk=%v, want %v", id, ok, statErr == nil, want)
		}
	}
}

func TestLoadRestoresBuildsAndFailsUnfinished(t *testing.T) {
	dir := t.TempDir()
	m := New(dir, 2, 3, blockingExec(make(chan struct{})), quiet)
	b, err := m.Start(spec(5, "main1"))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash: keep the log as it was before any result.
	path := filepath.Join(b.Dir, "events.ndjson")
	data, _ := os.ReadFile(path)
	m.Cancel(b.ID)
	waitDone(t, b)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	restarted := New(dir, 2, 3, blockingExec(make(chan struct{})), quiet)
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	got, ok := restarted.Get("5")
	if !ok || got.ServerID != "main1" || got.Running() {
		t.Fatalf("loaded build = %+v, ok=%v", got, ok)
	}
	if r := got.Log.Result(); r == nil || r.Status != events.StatusFailed || r.Error != "builder restarted" {
		t.Fatalf("result = %+v", r)
	}
}

func TestShutdownFailsRunningBuilds(t *testing.T) {
	m := New(t.TempDir(), 2, 3, blockingExec(make(chan struct{})), quiet)
	b, _ := m.Start(spec(1, "main1"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if r := b.Log.Result(); r == nil || r.Status != events.StatusFailed || r.Error != "builder shutting down" {
		t.Fatalf("result = %+v", r)
	}
	if _, err := m.Start(spec(2, "main2")); !errors.Is(err, ErrShutdown) {
		t.Fatalf("Start after shutdown: err = %v", err)
	}
}

func TestIfAlone(t *testing.T) {
	release := make(chan struct{})
	m := New(t.TempDir(), 2, 3, blockingExec(release), quiet)
	a, err := m.Start(spec(1, "main1"))
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	if !m.IfAlone(a, func() {
		ran = true
		// Starting another build must wait until fn returns.
		started := make(chan error, 1)
		go func() { _, err := m.Start(spec(9, "main9")); started <- err }()
		select {
		case <-started:
			t.Error("a build started while IfAlone held the manager")
		case <-time.After(50 * time.Millisecond):
		}
	}) || !ran {
		t.Fatal("IfAlone did not run fn for the only build")
	}

	// Build 9 started once fn returned.
	deadline := time.Now().Add(5 * time.Second)
	for len(m.Running()) != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if m.IfAlone(a, func() { t.Error("fn ran with two builds in progress") }) {
		t.Fatal("IfAlone reported running alongside another build")
	}
	close(release)
	waitDone(t, a)
}

func TestDrainAcceptedBuilds(t *testing.T) {
	for _, expire := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			m := New(t.TempDir(), 1, 3, blockingExec(release), quiet)
			first, err := m.Start(spec(1, "a"))
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			queued, err := m.Start(spec(2, "b"))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- m.Drain(ctx) }()
			synctest.Wait()
			if _, err := m.Start(spec(3, "c")); !errors.Is(err, ErrShutdown) {
				t.Fatalf("Start during drain: %v", err)
			}
			select {
			case err := <-done:
				t.Fatalf("drain returned early: %v", err)
			default:
			}
			if expire {
				if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("drain: %v", err)
				}
				if err := m.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				close(release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			for _, b := range []*Build{first, queued} {
				r := b.Log.Result()
				if r == nil || (!expire && r.Status != events.StatusSucceeded) || (expire && (r.Status != events.StatusFailed || r.Error != "builder shutting down")) {
					t.Errorf("build %s: %+v", b.ID, r)
				}
			}
		})
	}
}
